//go:build linux || darwin

package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// linkedGitFile is a checkout where a file git reads its configuration or git
// dir from is a link. The folder outside, when not "", is where it leads.
type linkedGitFile struct{ cwd, link, place, outside string }

// policy grants writes to the folder outside too, so that only the protection
// of the file keeps it as it is.
func (f linkedGitFile) policy(mode Mode) SandboxPolicy {
	policy := SandboxPolicy{Mode: mode}
	if f.outside != "" {
		policy.ExtraWritableRoots = []string{f.outside}
	}
	return policy
}

// linkedGitFiles makes, under base, each kind of file git finds through a link,
// leading to a file in store.
var linkedGitFiles = map[string]func(t *testing.T, base, store string) linkedGitFile{
	"config": func(t *testing.T, base, store string) linkedGitFile {
		cwd := fileLinkCheckout(t, base)
		return moveBehindLink(t, cwd, filepath.Join(cwd, ".git", "config"), store)
	},
	"included file": func(t *testing.T, base, store string) linkedGitFile {
		cwd := fileLinkCheckout(t, base)
		writeInclude(t, filepath.Join(cwd, ".git", "config"), "../included.cfg")
		appendFile(t, filepath.Join(cwd, "included.cfg"), "[user]\n\tname = one\n")
		return moveBehindLink(t, cwd, filepath.Join(cwd, "included.cfg"), store)
	},
	"included file in a linked folder": func(t *testing.T, base, store string) linkedGitFile {
		cwd := fileLinkCheckout(t, base)
		writeInclude(t, filepath.Join(cwd, ".git", "config"), "../shared/included.cfg")
		place := filepath.Join(store, "included.cfg")
		appendFile(t, place, "[user]\n\tname = one\n")
		symlink(t, store, filepath.Join(cwd, "shared"))
		return linkedGitFile{cwd: cwd, link: filepath.Join(cwd, "shared"), place: place}
	},
	"config.worktree": func(t *testing.T, base, store string) linkedGitFile {
		cwd := fileLinkCheckout(t, base)
		gittest.Run(t, cwd, "config", "extensions.worktreeConfig", "true")
		gittest.Run(t, cwd, "config", "--worktree", "user.name", "one")
		return moveBehindLink(t, cwd, filepath.Join(cwd, ".git", "config.worktree"), store)
	},
	"linked worktree's config.worktree": func(t *testing.T, base, store string) linkedGitFile {
		cwd, lane := fileLinkCheckout(t, base), filepath.Join(base, "lane")
		gittest.Run(t, cwd, "config", "extensions.worktreeConfig", "true")
		newWorktree(t, cwd, lane)
		gittest.Run(t, lane, "config", "--worktree", "user.name", "one")
		return moveBehindLink(t, lane, filepath.Join(cwd, ".git", "worktrees", "lane", "config.worktree"), store)
	},
	".git pointer file": func(t *testing.T, base, store string) linkedGitFile {
		cwd, lane := fileLinkCheckout(t, base), filepath.Join(base, "lane")
		newWorktree(t, cwd, lane)
		return moveBehindLink(t, lane, filepath.Join(lane, ".git"), store)
	},
}

func fileLinkCheckout(t *testing.T, base string) string {
	t.Helper()
	cwd := filepath.Join(base, "wt")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	newRepository(t, cwd)
	return cwd
}

// moveBehindLink moves file to store, through a second link beside it, so that
// file is a link to a link.
func moveBehindLink(t *testing.T, cwd, file, store string) linkedGitFile {
	t.Helper()
	place := filepath.Join(store, "file")
	if err := os.Rename(file, place); err != nil {
		t.Fatal(err)
	}
	symlink(t, place, filepath.Join(cwd, "between"))
	symlink(t, filepath.Join(cwd, "between"), file)
	return linkedGitFile{cwd: cwd, link: file, place: place}
}

// forEachLinkedGitFile runs check on each linked file, leading inside and outside
// the workspace, in both modes. check leaves the links as it finds them.
func forEachLinkedGitFile(t *testing.T, check func(t *testing.T, mode Mode, f linkedGitFile)) {
	requireGit(t)
	for name, prepare := range linkedGitFiles {
		for _, where := range []string{"inside", "outside"} {
			t.Run(name+"/"+where, func(t *testing.T) {
				base := varTmpDir(t)
				store := filepath.Join(base, "outside", "store")
				if err := os.MkdirAll(store, 0o755); err != nil {
					t.Fatal(err)
				}
				f := prepare(t, base, store)
				if where == "inside" {
					f = storeInside(t, f, store)
				} else {
					f.outside = filepath.Dir(store)
				}
				for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
					t.Run(mode.String(), func(t *testing.T) { check(t, mode, f) })
				}
			})
		}
	}
}

// storeInside moves the folder the links lead to into the workspace.
func storeInside(t *testing.T, f linkedGitFile, store string) linkedGitFile {
	t.Helper()
	inside := filepath.Join(f.cwd, "kept", "store")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(store, inside); err != nil {
		t.Fatal(err)
	}
	place := filepath.Join(inside, filepath.Base(f.place))
	if between := filepath.Join(f.cwd, "between"); isSymlink(between) {
		relink(t, place, between)
	} else {
		relink(t, inside, f.link)
	}
	return linkedGitFile{cwd: f.cwd, link: f.link, place: place}
}

func relink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, target, link)
}

func readLink(t *testing.T, path string) string {
	t.Helper()
	target, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("the link is gone: %v", err)
	}
	return target
}

// A Seatbelt session starts with a git file behind a link, and a bubblewrap one
// is refused.
func TestSessionsWithLinkedGitFiles(t *testing.T) {
	forEachLinkedGitFile(t, func(t *testing.T, mode Mode, f linkedGitFile) {
		checkBubblewrapRefuses(t, mode, f)
		checkSeatbeltHolds(t, mode, f)
	})
}

// checkSeatbeltHolds checks that the profile denies writing every link and the
// file, and that a changed link refuses the next command and every policy derived
// from the session.
func checkSeatbeltHolds(t *testing.T, mode Mode, f linkedGitFile) {
	w := grantWrapper(t, hostWithHome(t, "darwin"), f.policy(mode), f.cwd)
	rp := w.Policy()
	text, params := SeatbeltPolicy(rp, w.SessionDirs(), identifier.ResolveClean)
	inWorktrees := filepath.Base(filepath.Dir(filepath.Dir(f.link))) == "worktrees" // the scoped rule holds these
	for _, p := range []string{f.link, f.place} {
		if !slices.Contains(rp.Git.ProtectedPaths, p) {
			t.Errorf("%s is writable by the file tools", p)
		}
		if !writeDenied(text, params, p) && (p != f.link || !inWorktrees) {
			t.Errorf("%s is not write-denied", p)
		}
	}
	if store := filepath.Dir(f.place); writeDenied(text, params, store) {
		t.Errorf("the whole folder %s is write-denied", store)
	} else if !unlinkDenied(text, params, store) {
		t.Errorf("%s is not pinned", store)
	}
	derive := func() []error {
		_, rerooted := rp.ReRoot(f.cwd)
		_, control := rp.ControlPolicy(f.cwd)
		return []error{w.checkSpawn(rp.spawnNames()), rerooted, control}
	}
	for _, err := range derive() {
		if err != nil {
			t.Fatalf("nothing changed: %v", err)
		}
	}
	target := readLink(t, f.link)
	if err := os.WriteFile(filepath.Join(f.cwd, "other"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	relink(t, filepath.Join(f.cwd, "other"), f.link)
	defer relink(t, target, f.link)
	for i, err := range derive() {
		if filepath.Base(f.link) == ".git" && i > 0 {
			if err == nil {
				t.Error("a derived policy accepted a changed .git")
			}
			continue
		}
		requirePolicyRefusal(t, err)
		if !strings.Contains(err.Error(), f.link) || !strings.Contains(err.Error(), target) {
			t.Errorf("%v does not name %s and %s", err, f.link, target)
		}
	}
}

// A file git reads that became a link since the session started refuses every
// policy derived from it.
func TestDerivedPoliciesRefuseAConfigThatBecameALink(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	rp := grantWrapper(t, hostWithHome(t, "darwin"), SandboxPolicy{Mode: ModeWorkspaceWrite}, cwd).Policy()
	linkConfig(t, cwd, filepath.Join(clean(t.TempDir()), "shared.cfg"), "../included.cfg")
	_, err := rp.ReRoot(cwd)
	requirePolicyRefusal(t, err)
}

// checkBubblewrapRefuses checks that a session is refused where nothing holds a
// link in place, naming the link and where it leads.
func checkBubblewrapRefuses(t *testing.T, mode Mode, f linkedGitFile) {
	facts := hostWithHome(t, "linux")
	rp, err := Resolve(SandboxPolicy{Mode: mode}, facts, f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	requirePolicyRefusal(t, err)
	links := []string{f.link, filepath.Join(f.cwd, "between")}
	if !slices.ContainsFunc(links, func(l string) bool {
		target, lerr := os.Readlink(l)
		return lerr == nil && strings.Contains(err.Error(), l) && strings.Contains(err.Error(), target)
	}) {
		t.Errorf("%v names no link and its target", err)
	}
}

// hostWithHome is a host of the given system with a home of its own.
func hostWithHome(t *testing.T, goos string) HostFacts {
	t.Helper()
	facts := narrowTestFacts(goos)
	facts.Home = clean(t.TempDir())
	return facts
}

// What a command costs stays the same however many linked worktrees keep their
// config.worktree behind a link: the paths walked before it are constant, and
// each distinct file the links lead to has one deny rule in the profile. The
// file tools write none of those files, also in an extra writable root.
func TestLinkedWorktreeConfigsCostOneRuleEach(t *testing.T) {
	requireGit(t)
	type size struct{ names, walked, params, rules int }
	for _, shared := range []bool{false, true} {
		for _, where := range []string{"outside", "extra root"} {
			t.Run(fmt.Sprintf("shared=%v/%s", shared, where), func(t *testing.T) {
				measure := func(n int) (seatbelt, bubblewrap size) {
					hub, _ := materializeWorktrees(t, n, false)
					store := varTmpDir(t)
					policy := SandboxPolicy{Mode: ModeWorkspaceWrite}
					if where == "extra root" {
						policy.ExtraWritableRoots = []string{store}
					}
					var targets []string
					for i := range n {
						target := filepath.Join(store, "shared.cfg")
						if !shared {
							target = filepath.Join(store, fmt.Sprintf("lane%d.cfg", i))
						}
						if !slices.Contains(targets, target) {
							appendFile(t, target, "[user]\n\tname = x\n")
						}
						entry := filepath.Join(hub, ".git", "worktrees", fmt.Sprintf("lane%d", i), "config.worktree")
						symlink(t, target, entry)
						targets = append(targets, target)
					}
					rp := mustResolve(t, policy, hostWithHome(t, "linux"), hub)
					bubblewrap = size{names: len(rp.spawnNames()), walked: walkedNames(rp), params: len(rp.pinnedSurfaces())}
					rp = mustResolve(t, policy, hostWithHome(t, "darwin"), hub)
					w, err := NewWrapper(rp, rp.HostBinaryPath(), SessionDirs{})
					if err != nil {
						t.Fatal(err)
					}
					text, params := SeatbeltPolicy(w.policy, SessionDirs{}, identifier.ResolveClean)
					for _, target := range targets {
						if !writeDenied(text, params, target) {
							t.Errorf("%s is writable by commands", target)
						}
						if where == "extra root" && !unlinkDenied(text, params, store) {
							t.Errorf("%s can be replaced", store)
						}
						if !slices.Contains(rp.GitSurfacesHolding(target), target) {
							t.Errorf("%s is writable by the file tools", target)
						}
					}
					return size{len(rp.spawnNames()), walkedNames(rp), len(params), strings.Count(text, "(deny file-write* ")}, bubblewrap
				}
				one, oneLinux := measure(1)
				many, manyLinux := measure(21)
				t.Logf("seatbelt: 1 worktree %+v, 21 worktrees %+v", one, many)
				more := 20 * 2 // a path has two spellings
				if shared {
					more = 0
				}
				if want := (size{one.names, one.walked, one.params + more, one.rules + more}); many != want {
					t.Errorf("seatbelt: 21 worktrees cost %+v, want %+v", many, want)
				}
				if oneLinux != manyLinux {
					t.Errorf("bubblewrap: 1 worktree costs %+v, 21 cost %+v", oneLinux, manyLinux)
				}
			})
		}
	}
}

// A policy whose commands write nothing derives others whatever became a link.
func TestReadOnlyPolicyDerivesPastAConfigThatBecameALink(t *testing.T) {
	requireGit(t)
	for _, goos := range []string{"linux", "darwin"} {
		cwd := materializeWorkspace(t, MainCheckout)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly}, hostWithHome(t, goos), cwd)
		linkConfig(t, cwd, filepath.Join(clean(t.TempDir()), "shared.cfg"), "../included.cfg")
		if _, err := rp.ReRoot(cwd); err != nil {
			t.Errorf("%s: %v", goos, err)
		}
	}
}

// A session whose .git is a link moves to a linked worktree of its repository,
// also when a config names an included file through that link.
func TestIncludeThroughALinkedGitDirMovesToALinkedWorktree(t *testing.T) {
	requireGit(t)
	base := varTmpDir(t)
	cwd, store, lane := fileLinkCheckout(t, base), filepath.Join(base, "store"), filepath.Join(base, "lane")
	entry := filepath.Join(cwd, ".git")
	if err := os.Rename(entry, store); err != nil {
		t.Fatal(err)
	}
	symlink(t, store, entry)
	gittest.Run(t, cwd, "config", "core.worktree", cwd)
	newWorktree(t, cwd, lane)
	appendFile(t, filepath.Join(store, "included.cfg"), "[user]\n\tname = one\n")
	writeInclude(t, filepath.Join(store, "config"), filepath.Join(entry, "included.cfg"))
	rp := grantWrapper(t, hostWithHome(t, "darwin"), SandboxPolicy{Mode: ModeWorkspaceWrite}, cwd).Policy()
	if _, err := rp.ReRoot(lane); err != nil {
		t.Error(err)
	}
}

// Every file git reads configuration from through a config that is a link, or
// through an include below the home directory, is protected where a write root
// holds it: at its spelling and where it leads.
func TestConfigIncludesAreProtectedThroughLinks(t *testing.T) {
	requireGit(t)
	for name, tc := range map[string]struct {
		setup func(t *testing.T, cwd, outside string)
		want  []string // relative to the workspace
	}{
		"a linked config": {func(t *testing.T, cwd, outside string) {
			linkConfig(t, cwd, filepath.Join(outside, "shared.cfg"), filepath.Join(cwd, "included.cfg"))
		}, []string{"included.cfg"}},
		"a linked config's relative include": {func(t *testing.T, cwd, outside string) {
			linkConfig(t, cwd, filepath.Join(outside, "shared.cfg"), "../included.cfg")
		}, []string{"included.cfg"}},
		"a linked config inside the workspace": {func(t *testing.T, cwd, _ string) {
			linkConfig(t, cwd, filepath.Join(cwd, "shared.cfg"), "../included.cfg")
		}, []string{"shared.cfg", "included.cfg"}},
		"a linked include outside": {func(t *testing.T, cwd, outside string) {
			writeInclude(t, filepath.Join(outside, "real.cfg"), filepath.Join(cwd, "included.cfg"))
			symlink(t, filepath.Join(outside, "real.cfg"), filepath.Join(outside, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(outside, "link.cfg"))
		}, []string{"included.cfg"}},
		"an include outside that leads inside": {func(t *testing.T, cwd, outside string) {
			symlink(t, filepath.Join(cwd, "included.cfg"), filepath.Join(outside, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(outside, "link.cfg"))
		}, []string{"included.cfg"}},
		"a link between an include and its file": {func(t *testing.T, cwd, outside string) {
			symlink(t, filepath.Join(outside, "real.cfg"), filepath.Join(cwd, "between.cfg"))
			symlink(t, filepath.Join(cwd, "between.cfg"), filepath.Join(outside, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(outside, "link.cfg"))
		}, []string{"between.cfg"}},
		"an include linked within the workspace": {func(t *testing.T, cwd, _ string) {
			symlink(t, "real.cfg", filepath.Join(cwd, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), "../link.cfg")
		}, []string{"link.cfg", "real.cfg"}},
		"an include above a linked folder": {func(t *testing.T, cwd, outside string) {
			if err := os.Mkdir(filepath.Join(cwd, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join(cwd, "sub"), filepath.Join(outside, "to-sub"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), outside+"/to-sub/../included.cfg")
		}, []string{"included.cfg"}},
		"a home include": {func(t *testing.T, cwd, _ string) {
			t.Setenv("HOME", filepath.Dir(cwd))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), "~/"+filepath.Base(cwd)+"/included.cfg")
		}, []string{"included.cfg"}},
		"a parent directory link outside the workspace": {func(t *testing.T, cwd, outside string) {
			alias := filepath.Join(outside, "parent")
			symlink(t, filepath.Dir(cwd), alias)
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(alias, filepath.Base(cwd), "included.cfg"))
		}, []string{"included.cfg"}},
	} {
		t.Run(name, func(t *testing.T) {
			cwd, outside := materializeWorkspace(t, MainCheckout), clean(t.TempDir())
			tc.setup(t, cwd, outside)
			forEachSystem(t, HostFacts{Home: clean(t.TempDir())}, func(t *testing.T, facts HostFacts) {
				for _, mode := range []Mode{ModeRestricted, ModeWorkspaceWrite} {
					rp, err := Resolve(SandboxPolicy{Mode: mode}, facts, cwd)
					if err != nil {
						t.Fatalf("Resolve %v: %v", mode, err)
					}
					for _, rel := range tc.want {
						if p := filepath.Join(cwd, rel); !slices.Contains(rp.Git.ProtectedPaths, p) {
							t.Errorf("%v: %s is not protected: %v", mode, p, rp.Git.ProtectedPaths)
						}
					}
					if name == "a parent directory link outside the workspace" {
						alias := filepath.Join(outside, "parent")
						if slices.Contains(rp.Git.ProtectedPaths, alias) {
							t.Errorf("%v: parent symlink %s was added to ProtectedPaths: %v", mode, alias, rp.Git.ProtectedPaths)
						}
						if facts.OS == "darwin" {
							text, params := SeatbeltPolicy(rp, SessionDirs{}, nil)
							if writeDenied(text, params, alias) {
								t.Errorf("%v: Seatbelt write-denied parent symlink %s", mode, alias)
							}
						}
					}
				}
			})
		})
	}
}

// An include symlink inside an extra writable root is protected alongside its
// target file, while a symlinked parent directory outside every writable root
// stays unprotected.
func TestIncludeSymlinkInExtraWritableRootIsProtected(t *testing.T) {
	requireGit(t)
	cwd, extra, outside := materializeWorkspace(t, MainCheckout), clean(t.TempDir()), clean(t.TempDir())
	link := filepath.Join(extra, "link.cfg")
	target := filepath.Join(outside, "real.cfg")
	appendFile(t, target, "[user]\n\tname = one\n")
	symlink(t, target, link)
	writeInclude(t, filepath.Join(cwd, ".git", "config"), link)
	forEachSystem(t, HostFacts{Home: clean(t.TempDir())}, func(t *testing.T, facts HostFacts) {
		for _, mode := range []Mode{ModeRestricted, ModeWorkspaceWrite} {
			rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: []string{extra}}, facts, cwd)
			if err != nil {
				t.Fatalf("Resolve %v: %v", mode, err)
			}
			for _, p := range []string{link, target} {
				if !slices.Contains(rp.Git.ProtectedPaths, p) {
					t.Errorf("%v: %s is not protected: %v", mode, p, rp.Git.ProtectedPaths)
				}
			}
			if facts.OS == "darwin" {
				text, params := SeatbeltPolicy(rp, SessionDirs{}, nil)
				for _, p := range []string{link, target} {
					if !writeDenied(text, params, p) {
						t.Errorf("%v: Seatbelt did not write-deny %s", mode, p)
					}
				}
			}
		}
	})
}

// A linked config larger than the reader's bound is not read.
func TestALinkedConfigIsReadWithinItsBound(t *testing.T) {
	requireGit(t)
	cwd, outside := materializeWorkspace(t, MainCheckout), clean(t.TempDir())
	shared := filepath.Join(outside, "shared.cfg")
	linkConfig(t, cwd, shared, "../included.cfg")
	appendFile(t, shared, strings.Repeat("# pad\n", gitConfigMaxBytes/6+1))
	if l := classify(t, cwd); slices.Contains(l.ProtectedPaths, filepath.Join(cwd, "included.cfg")) {
		t.Errorf("a config over %d bytes was read: %v", gitConfigMaxBytes, l.ProtectedPaths)
	}
}

// linkConfig moves the workspace's git config to shared, including include, and
// leaves a link to it.
func linkConfig(t *testing.T, cwd, shared, include string) {
	t.Helper()
	config := filepath.Join(cwd, ".git", "config")
	writeInclude(t, config, include)
	if err := os.Rename(config, shared); err != nil {
		t.Fatal(err)
	}
	symlink(t, shared, config)
}

// writeInclude adds an include of path to the git config file.
func writeInclude(t *testing.T, file, path string) {
	t.Helper()
	appendFile(t, file, "[include]\n\tpath = "+path+"\n")
}

// A .git that is a link to a pointer file is read as git reads it, and the pointer
// file is protected in its place.
func TestALinkedGitPointerFileIsFollowed(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, LinkedWorktree)
	pointer := filepath.Join(cwd, "pointer")
	if err := os.Rename(filepath.Join(cwd, ".git"), pointer); err != nil {
		t.Fatal(err)
	}
	symlink(t, "pointer", filepath.Join(cwd, ".git"))
	l := classify(t, cwd)
	if l.Kind != LinkedWorktree || l.OutsideRefused {
		t.Errorf("classified as %v with outside grants refused %v, want %v and false", l.Kind, l.OutsideRefused, LinkedWorktree)
	}
	for _, p := range []string{filepath.Join(cwd, ".git"), pointer} {
		if !slices.Contains(l.ProtectedPaths, p) {
			t.Errorf("%s is not protected: %v", p, l.ProtectedPaths)
		}
	}
	forEachSystem(t, HostFacts{Home: clean(t.TempDir())}, func(t *testing.T, facts HostFacts) {
		if _, err := Resolve(SandboxPolicy{Mode: ModeReadOnly}, facts, cwd); err != nil {
			t.Errorf("read-only: %v", err)
		}
	})
}

// A config include naming a FIFO or a device is not read, so classification
// neither blocks nor reads without bound.
func TestClassifyDoesNotReadAnIncludeThatIsAFIFOOrDevice(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	fifo := filepath.Join(cwd, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	fifoLink, deviceLink := filepath.Join(cwd, "fifo-link"), filepath.Join(cwd, "device-link")
	symlink(t, fifo, fifoLink)
	symlink(t, "/dev/zero", deviceLink)
	// Written directly: git itself would block reading the FIFO include.
	config := filepath.Join(cwd, ".git", "config")
	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[include]\n\tpath = " + fifo + "\n\tpath = /dev/zero\n\tpath = " + fifoLink + "\n\tpath = " + deviceLink + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ClassifyWorkspace(cwd, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ClassifyWorkspace: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("classification blocked on a FIFO or device include")
	}
}

// createInDir runs createSurfaceBeneath for rel beneath a descriptor on dir.
func createInDir(t *testing.T, dir, rel string) error {
	t.Helper()
	fd, err := OpenNoSymlinks(dir, DirOpenFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	content, isDir := GitLayout{}.inertContent(filepath.Join(dir, rel))
	return createSurfaceBeneath(fd, rel, content, isDir)
}

func TestCreateSurfaceBeneath(t *testing.T) {
	t.Run("writes inert content", func(t *testing.T) {
		dir := canonicalTempDir(t)
		if err := createInDir(t, dir, "commondir"); err != nil {
			t.Fatalf("createSurfaceBeneath: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "commondir")); err != nil || string(got) != ".\n" {
			t.Fatalf("content = %q, err = %v; want %q", got, err, ".\n")
		}
	})
	t.Run("leaves existing file", func(t *testing.T) {
		dir := canonicalTempDir(t)
		path := filepath.Join(dir, "commondir")
		if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := createInDir(t, dir, "commondir"); err != nil {
			t.Fatalf("createSurfaceBeneath on an existing file: %v", err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
			t.Fatalf("content = %q, err = %v; want original unchanged", got, err)
		}
	})
	t.Run("creates missing parents", func(t *testing.T) {
		dir := canonicalTempDir(t)
		if err := createInDir(t, dir, filepath.Join("a", "b", "inc.cfg")); err != nil {
			t.Fatalf("createSurfaceBeneath: %v", err)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "a", "b", "inc.cfg")); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
			t.Fatalf("include target = %v, %v; want an empty regular file", fi, err)
		}
	})
	t.Run("refuses linked parent", func(t *testing.T) {
		dir, outside := canonicalTempDir(t), t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dir, "a")); err != nil {
			t.Fatal(err)
		}
		if err := createInDir(t, dir, filepath.Join("a", "inc.cfg")); err == nil {
			t.Fatal("createSurfaceBeneath followed a linked parent")
		}
		if _, err := os.Lstat(filepath.Join(outside, "inc.cfg")); err == nil {
			t.Fatal("a surface was created through a link")
		}
	})
}

// A submodule whose git dir sits under a directory named worktrees keeps a
// working repository after its missing commondir is created.
func TestNewWrapperKeepsASubmoduleUnderWorktreesWorking(t *testing.T) {
	super, sub := submoduleAt(t, "worktrees/foo")
	rp := acceptFixturePolicy(t, ModeWorkspaceWrite, super)
	if _, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{}); err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	if out, err := exec.Command("git", "-C", sub, "rev-parse", "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("the submodule no longer works: %v\n%s", err, out)
	}
}

// writeGranted reports whether a writable root of the profile holds path.
func writeGranted(params []DirParam, path string) bool {
	return slices.ContainsFunc(params, func(p DirParam) bool {
		return strings.HasPrefix(p.Key, "WRITABLE_ROOT_") && identifier.PathUnder(path, p.Path)
	})
}

// readGranted reports whether a readable root of the profile holds path.
func readGranted(params []DirParam, path string) bool {
	return slices.ContainsFunc(params, func(p DirParam) bool {
		return (strings.HasPrefix(p.Key, "READABLE_ROOT_") || strings.HasPrefix(p.Key, "GIT_READABLE_ROOT_")) &&
			identifier.PathUnder(path, p.Path)
	})
}

// linkGitData moves the git data directory leaf of cwd's repository to a store
// outside it and leaves a link.
func linkGitData(t *testing.T, cwd, leaf string) (link, store string) {
	t.Helper()
	store = filepath.Join(varTmpDir(t), leaf)
	link = filepath.Join(classify(t, cwd).CommonDir, leaf)
	if err := os.MkdirAll(link, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(store, os.DirFS(link)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link, link+".old"); err != nil {
		t.Fatal(err)
	}
	symlink(t, store, link)
	return link, store
}

// Git data kept elsewhere through a link is granted where the link led when the
// session started, in the session and in every policy derived from it.
func TestSeatbeltGrantsLinkedGitDataAtItsRecordedPlace(t *testing.T) {
	requireGit(t)
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
			for _, leaf := range []string{"objects", "logs", "rr-cache"} {
				t.Run(fmt.Sprintf("%s/%s/%s", mode, kind, leaf), func(t *testing.T) {
					cwd := materializeWorkspace(t, kind)
					link, store := linkGitData(t, cwd, leaf)
					w := grantWrapper(t, hostWithHome(t, "darwin"), SandboxPolicy{Mode: mode}, cwd)
					if err := w.checkSpawn(w.policy.spawnNames()); err != nil {
						t.Fatal(err)
					}
					other := varTmpDir(t)
					check := func(when string, rp ResolvedPolicy) {
						t.Helper()
						text, params := SeatbeltPolicy(rp, w.SessionDirs(), identifier.ResolveClean)
						if !writeGranted(params, filepath.Join(store, "file")) {
							t.Errorf("%s: %s is not writable", when, store)
						}
						if !readGranted(params, filepath.Join(store, "file")) {
							t.Errorf("%s: %s is not readable", when, store)
						}
						if mode == ModeRestricted && strings.Contains(text, `(remote unix-socket (subpath (param "GIT_READABLE_ROOT_`) {
							t.Errorf("%s: linked git data target granted unix-socket access", when)
						}
						if writeGranted(params, filepath.Join(other, "file")) {
							t.Errorf("%s: %s is writable", when, other)
						}
						if mode == ModeRestricted && readGranted(params, filepath.Join(other, "file")) {
							t.Errorf("%s: %s is readable", when, other)
						}
					}
					check("at the start", w.policy)
					relink(t, other, link)
					check("with the link changed", w.policy)
					child, err := w.policy.ReRoot(cwd)
					if err != nil {
						t.Fatal(err)
					}
					check("derived with the link changed", *child)
				})
			}
		}
	}
}

// A repository-controlled git metadata symlink pointing at a broad shared root
// (such as /) must not expand Seatbelt's restricted read or unix-socket scope.
func TestSeatbeltRefusesBroadLinkedGitDataReadGrant(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	link := filepath.Join(classify(t, cwd).CommonDir, "rr-cache")
	symlink(t, "/", link)
	w := grantWrapper(t, hostWithHome(t, "darwin"), SandboxPolicy{Mode: ModeRestricted}, cwd)
	text, params := SeatbeltPolicy(w.policy, w.SessionDirs(), identifier.ResolveClean)
	for _, p := range params {
		if strings.HasPrefix(p.Key, "GIT_READABLE_ROOT_") && p.Path == "/" {
			t.Errorf("broad symlink target granted file-read*: %+v", p)
		}
	}
	if strings.Contains(text, `(remote unix-socket (subpath (param "GIT_READABLE_ROOT_`) {
		t.Errorf("linked git data target granted unix-socket access:\n%s", text)
	}
}

// Replacing the external directory a linked git data entry resolved to with a
// symlink mid-session refuses the next Seatbelt spawn.
func TestSeatbeltRefusesLinkedGitDataTargetReplacedByLink(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	_, store := linkGitData(t, cwd, "objects")
	w := grantWrapper(t, hostWithHome(t, "darwin"), SandboxPolicy{Mode: ModeWorkspaceWrite}, cwd)
	if err := w.checkSpawn(w.policy.spawnNames()); err != nil {
		t.Fatal(err)
	}
	other := varTmpDir(t)
	if err := os.Rename(store, store+".old"); err != nil {
		t.Fatal(err)
	}
	symlink(t, other, store)
	err := w.checkSpawn(w.policy.spawnNames())
	requirePolicyRefusal(t, err)
}

// A repository made in the workspace during the session gets no write outside
// the workspace through a link in its git data.
func TestDerivedPolicyGrantsNoGitDataOutsideTheWorkspace(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, hostWithHome(t, "darwin"), cwd)
	nested := filepath.Join(cwd, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	newRepository(t, nested)
	_, store := linkGitData(t, nested, "objects")
	child, err := rp.ReRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	if _, params := SeatbeltPolicy(*child, SessionDirs{}, identifier.ResolveClean); writeGranted(params, filepath.Join(store, "file")) {
		t.Errorf("%s is writable", store)
	}
}

// linkConfigInsideItsEntry gives a checkout a linked worktree whose
// config.worktree leads to a file through a second link in the same entry.
func linkConfigInsideItsEntry(t *testing.T) (hub, link, file string) {
	t.Helper()
	hub, _ = materializeWorktrees(t, 1, false)
	entry := filepath.Join(hub, ".git", "worktrees", "lane0")
	link, file = filepath.Join(entry, "second"), filepath.Join(varTmpDir(t), "file")
	appendFile(t, file, "[user]\n\tname = one\n")
	symlink(t, file, link)
	symlink(t, "second", filepath.Join(entry, "config.worktree"))
	return hub, link, file
}

// The profile denies each link on the way to another worktree's config that the
// rule for the whole registry leaves out.
func TestSeatbeltDeniesLinksInAWorktreeEntry(t *testing.T) {
	requireGit(t)
	hub, link, file := linkConfigInsideItsEntry(t)
	rp := grantWrapper(t, hostWithHome(t, "darwin"), SandboxPolicy{Mode: ModeWorkspaceWrite}, hub).Policy()
	text, params := SeatbeltPolicy(rp, SessionDirs{}, identifier.ResolveClean)
	for _, p := range []string{link, file} {
		if !writeDenied(text, params, p) {
			t.Errorf("%s is not write-denied", p)
		}
	}
	if own := filepath.Join(filepath.Dir(link), "config.worktree"); writeDenied(text, params, own) {
		t.Errorf("%s has a rule of its own beside the registry's", own)
	}
}

// linkedPointerWorktree makes a linked worktree whose .git is a link to its
// pointer file.
func linkedPointerWorktree(t *testing.T) string {
	t.Helper()
	cwd := materializeWorkspace(t, LinkedWorktree)
	entry := filepath.Join(cwd, ".git")
	return moveBehindLink(t, cwd, entry, clean(t.TempDir())).cwd
}

// Two worktrees whose .git lead to one pointer file: only the one its entry names
// is granted the git dir.
func TestAPointerFileOfAnotherWorktreeGrantsNothing(t *testing.T) {
	requireGit(t)
	owner := linkedPointerWorktree(t)
	pointer := physicalLanding(filepath.Join(owner, ".git"))
	other := clean(t.TempDir())
	symlink(t, pointer, filepath.Join(other, ".git"))
	if !classify(t, other).OutsideRefused {
		t.Errorf("%s is granted the git dir of %s", other, owner)
	}
	// The worktree the pointer file is in is not the one the entry names either.
	holder := clean(t.TempDir())
	if err := os.Rename(pointer, filepath.Join(holder, ".git")); err != nil {
		t.Fatal(err)
	}
	relink(t, filepath.Join(holder, ".git"), filepath.Join(owner, "between"))
	if !classify(t, holder).OutsideRefused {
		t.Errorf("%s is granted the git dir of %s", holder, owner)
	}
}

// includeThroughLinkedHooks makes a checkout whose .git/hooks is a link to store
// and whose config includes a file there through it, and one through an ordinary
// linked folder named hooks as well.
func includeThroughLinkedHooks(t *testing.T) (cwd, store string) {
	t.Helper()
	cwd, store = materializeWorkspace(t, MainCheckout), filepath.Join(varTmpDir(t), "hooks")
	link := filepath.Join(cwd, ".git", "hooks")
	if err := os.RemoveAll(link); err != nil {
		t.Fatal(err)
	}
	ordinary := filepath.Join(cwd, "kept")
	for _, dir := range []string{store, ordinary} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		appendFile(t, filepath.Join(dir, "included.cfg"), "[user]\n\tname = one\n")
	}
	symlink(t, store, link)
	symlink(t, "kept", filepath.Join(cwd, "hooks"))
	for _, included := range []string{"hooks/included.cfg", "../hooks/included.cfg", "../hooks/included.cfg"} {
		writeInclude(t, filepath.Join(cwd, ".git", "config"), included)
	}
	return cwd, store
}

// What .git/hooks leads to stays protected from commands and file tools, while
// an ordinary linked folder stays writable beneath.
func TestLinkedHooksFolderStaysProtected(t *testing.T) {
	requireGit(t)
	cwd, store := includeThroughLinkedHooks(t)
	policy := SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{filepath.Dir(store)}}
	rp := grantWrapper(t, hostWithHome(t, "darwin"), policy, cwd).Policy()
	text, params := SeatbeltPolicy(rp, SessionDirs{}, identifier.ResolveClean)
	if !writeDenied(text, params, store) {
		t.Errorf("commands can write in %s", store)
	}
	held := func(path string) bool {
		return isUnderAnyRoot(path, rp.GitSurfacesHolding(path))
	}
	if hook := filepath.Join(store, "pre-commit"); !held(hook) {
		t.Errorf("the file tools can write %s", hook)
	}
	kept := filepath.Join(cwd, "kept")
	if writeDenied(text, params, kept) || held(filepath.Join(kept, "file")) || held(filepath.Join(cwd, "hooks", "file")) {
		t.Errorf("%s, an ordinary linked folder, is protected beneath", kept)
	}
}

// checkRootsKeepTheirPlace checks every folder a session may write: its
// workspace, in a git repository or not, an extra write root, its scratch and
// its temp. A command cannot put a link in the place of one. When something
// outside the sandbox does, there or above the workspace, commands are refused
// until the folder is back. The workspace is opened through a link, which works
// like any other. run runs one command.
func checkRootsKeepTheirPlace(t *testing.T, facts HostFacts, run func(w *Wrapper, cwd, script string) error) {
	t.Helper()
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		for _, c := range []struct {
			git   bool
			moved string
		}{{false, "above/workspace"}, {true, "above/workspace"}, {false, "above"}, {true, "extra"}, {false, "scratch"}, {false, "tmp"}} {
			t.Run(fmt.Sprintf("%s/git=%v/%s", mode, c.git, c.moved), func(t *testing.T) {
				base := varTmpDir(t)
				cwd, other, extra := filepath.Join(base, "above", "workspace"), filepath.Join(base, "other"), filepath.Join(base, "extra")
				dirs := SessionDirs{Scratch: filepath.Join(base, "scratch"), Tmp: filepath.Join(base, "tmp")}
				for _, dir := range []string{cwd, filepath.Join(other, "workspace"), extra, dirs.Scratch, dirs.Tmp} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if c.git {
					newRepository(t, cwd)
				}
				opened := filepath.Join(base, "opened")
				symlink(t, cwd, opened)
				rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: []string{extra}}, facts, opened)
				if err != nil {
					t.Fatal(err)
				}
				w, err := NewWrapper(rp, rp.HostBinaryPath(), dirs)
				if err != nil {
					t.Fatal(err)
				}
				place := filepath.Join(base, c.moved)
				writes := fmt.Sprintf("for d in %s %s %s %s; do echo x > $d/file || exit 1; done", cwd, extra, dirs.Scratch, dirs.Tmp)
				if err := run(w, opened, fmt.Sprintf("%[3]s; cd /; mv %[1]s %[1]s.old; rmdir %[1]s; ln -sfn %[2]s %[1]s; true", place, other, writes)); err != nil {
					t.Fatalf("a workspace opened through a link: %v", err)
				}
				if !isRealDir(place) {
					t.Fatalf("a command replaced %s", place)
				}

				if err := os.Rename(place, place+".old"); err != nil {
					t.Fatal(err)
				}
				symlink(t, other, place)
				err = run(w, opened, writes)
				requirePolicyRefusal(t, err)
				if !strings.Contains(err.Error(), place) {
					t.Errorf("%v does not name %s", err, place)
				}
				for _, file := range []string{filepath.Join(other, "file"), filepath.Join(other, "workspace", "file")} {
					if _, err := os.Lstat(file); err == nil {
						t.Errorf("a command wrote %s", file)
					}
				}

				if err := os.Remove(place); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(place+".old", place); err != nil {
					t.Fatal(err)
				}
				if err := run(w, opened, writes); err != nil {
					t.Errorf("with the folder back: %v", err)
				}
			})
		}
	}
}

// runConfined runs a command under the real sandbox.
func runConfined(t *testing.T) func(w *Wrapper, cwd, script string) error {
	return func(w *Wrapper, cwd, script string) error {
		out, err := confineAndRun(t, w, cwd, script)
		if err != nil {
			t.Logf("output: %s", out)
		}
		return err
	}
}

func TestSeatbeltRefusesAMovedRoot(t *testing.T) {
	checkRootsKeepTheirPlace(t, hostWithHome(t, "darwin"), func(w *Wrapper, _, _ string) error {
		return w.checkSpawn(w.Policy().spawnNames())
	})
}

func TestBwrapRootsKeepTheirPlace(t *testing.T) {
	checkRootsKeepTheirPlace(t, requireRealBwrap(t), runConfined(t))
}

// The profile names each writable root and session directory by the place the
// session recorded, whatever is there when it is built.
func TestSeatbeltProfileGrantsRootsAtTheirRecordedPlace(t *testing.T) {
	base := varTmpDir(t)
	other := filepath.Join(base, "other")
	roots := map[string]string{}
	for _, name := range []string{"workspace", "extra", "scratch", "tmp"} {
		roots[name] = filepath.Join(base, name)
	}
	for _, dir := range []string{other, roots["workspace"], roots["extra"], roots["scratch"], roots["tmp"]} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: []string{roots["extra"]}}, hostWithHome(t, "darwin"), roots["workspace"])
		if err != nil {
			t.Fatal(err)
		}
		dirs := SessionDirs{Scratch: roots["scratch"], Tmp: roots["tmp"]}
		for name, root := range roots {
			if err := os.Rename(root, root+".old"); err != nil {
				t.Fatal(err)
			}
			symlink(t, other, root)
			_, params := SeatbeltPolicy(rp, dirs, identifier.ResolveClean)
			for _, p := range params {
				if p.Path == other {
					t.Errorf("%s, %s replaced by a link: %s names where the link leads", mode, name, p.Key)
				}
			}
			if err := os.Remove(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(root+".old", root); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// homeRepository makes a repository at base/home that holds evener's state dir and
// a tracked file in each of proj and other. It returns the home and the facts of a
// host whose home and state dir those are.
func homeRepository(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
	t.Helper()
	home := filepath.Join(base, "home")
	state := filepath.Join(home, ".local", "state", "evener")
	for _, dir := range []string{state, filepath.Join(home, "proj", "sub"), filepath.Join(home, "other")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"proj/tracked", "other/tracked"} {
		if err := os.WriteFile(filepath.Join(home, file), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := gitLayout("home repository", func() fstest.MapFS {
		made := t.TempDir()
		if err := os.CopyFS(made, os.DirFS(home)); err != nil {
			t.Fatal(err)
		}
		newRepository(t, made)
		gittest.Run(t, made, "add", "proj", "other")
		gittest.Run(t, made, "commit", "-q", "-m", "init")
		return readTree(t, filepath.Join(made, ".git"), withoutLogs)
	})
	if err := os.CopyFS(filepath.Join(home, ".git"), files); err != nil {
		t.Fatal(err)
	}
	facts.Home, facts.SessionStateDir, facts.EvenerStateRoots = home, state, []string{state}
	return home, facts
}

func narrowTestFacts(goos string) HostFacts {
	if goos == "darwin" {
		return HostFacts{OS: "darwin", SandboxExecPath: "/usr/bin/sandbox-exec"}
	}
	return bwrapFacts("")
}

// forEachSystem runs check with facts, a repository's, on a host of each system.
func forEachSystem(t *testing.T, facts HostFacts, check func(t *testing.T, facts HostFacts)) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			host := narrowTestFacts(goos)
			host.Home, host.SessionStateDir, host.EvenerStateRoots = facts.Home, facts.SessionStateDir, facts.EvenerStateRoots
			check(t, host)
		})
	}
}

// A session in a folder of a repository that holds evener's state gets that folder
// as its workspace, on both platforms, with the git data only where git can use it.
func TestAFolderOfARepositoryHoldingTheStateIsTheWorkspace(t *testing.T) {
	requireGit(t)
	for _, goos := range []string{"linux", "darwin"} {
		for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
			t.Run(goos+"/"+mode.String(), func(t *testing.T) {
				home, facts := homeRepository(t, clean(t.TempDir()), narrowTestFacts(goos))
				proj, commonDir := filepath.Join(home, "proj"), filepath.Join(home, ".git")
				rp := mustResolve(t, SandboxPolicy{Mode: mode}, facts, proj)
				for _, root := range rp.writableRoots() {
					if !identifier.PathUnder(root, proj) && !identifier.PathUnder(root, commonDir) {
						t.Errorf("%s is writable", root)
					}
				}
				if !slices.Contains(rp.FileTool.WriteRoots, proj) || !slices.Contains(rp.Spawned.WriteRoots, proj) {
					t.Errorf("the folder is not writable: %v, %v", rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
				}
				grantsGit := slices.Contains(rp.Spawned.WriteRoots, commonDir)
				if want := mode == ModeWorkspaceWrite; grantsGit != want {
					t.Errorf("git data granted: %t, want %t", grantsGit, want)
				}
				if grantsGit && (!slices.Contains(rp.Git.ProtectedPaths, filepath.Join(commonDir, "config")) ||
					!slices.Contains(rp.Git.ProtectedPaths, filepath.Join(commonDir, "hooks"))) {
					t.Errorf("git config and hooks are not protected: %v", rp.Git.ProtectedPaths)
				}
				line := EnforcementLine(rp)
				if !strings.Contains(line, proj) {
					t.Errorf("the startup line does not name the writable folder: %s", line)
				}
			})
		}
	}
}

// A folder that itself holds the state, by any spelling, stays refused, and a
// repository without the state keeps its whole root.
func TestOnlyAFolderWithoutTheStateIsNarrowedTo(t *testing.T) {
	requireGit(t)
	home, facts := homeRepository(t, clean(t.TempDir()), narrowTestFacts("linux"))
	link := filepath.Join(home, "proj", "to-local")
	symlink(t, filepath.Join(home, ".local"), link)
	for _, cwd := range []string{home, filepath.Join(home, ".local"), link, facts.SessionStateDir} {
		_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, cwd)
		requirePolicyRefusal(t, err)
	}
	facts.SessionStateDir, facts.EvenerStateRoots = "", nil
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, filepath.Join(home, "proj")); rp.Git.WorktreeRoot != home {
		t.Errorf("the workspace is %s, want the repository at %s", rp.Git.WorktreeRoot, home)
	}
}

// A session narrowed to a folder can move into it, to a worktree of the
// repository and back, but not to a folder beside it.
func TestReRootFromANarrowedFolder(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	home, facts := homeRepository(t, base, narrowTestFacts("linux"))
	proj, lane := filepath.Join(home, "proj"), filepath.Join(base, "lane")
	gittest.Run(t, home, "worktree", "add", "-q", lane)
	root := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, proj)
	inLane, err := root.ReRoot(lane)
	if err != nil {
		t.Fatalf("to a worktree of the repository: %v", err)
	}
	for from, rp := range map[string]*ResolvedPolicy{"the folder": &root, "the worktree": inLane} {
		for _, cwd := range []string{proj, filepath.Join(proj, "sub")} {
			if _, err := rp.ReRoot(cwd); err != nil {
				t.Errorf("from %s to %s: %v", from, cwd, err)
			}
		}
		for _, cwd := range []string{filepath.Join(home, "other"), home} {
			_, err := rp.ReRoot(cwd)
			requirePolicyRefusal(t, err)
		}
	}
	// A session that began in the worktree has no folder of the main checkout.
	fromLane := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, lane)
	_, err = fromLane.ReRoot(proj)
	requirePolicyRefusal(t, err)
}

// linkedGitDirRepository is homeRepository with a linked worktree, base/lane, and
// with its .git a link to proj/home.git.
func linkedGitDirRepository(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
	t.Helper()
	home, facts := homeRepository(t, base, facts)
	gitDir := filepath.Join(home, "proj", "home.git")
	if err := os.Rename(filepath.Join(home, ".git"), gitDir); err != nil {
		t.Fatal(err)
	}
	symlink(t, gitDir, filepath.Join(home, ".git"))
	gittest.Run(t, home, "config", "extensions.worktreeConfig", "true")
	gittest.Run(t, home, "worktree", "add", "-q", filepath.Join(base, "lane"))
	gittest.Run(t, filepath.Join(base, "lane"), "config", "--worktree", "user.name", "lane")
	return home, facts
}

// A folder that is in the repository's git dir is not narrowed to, in any writable
// mode and by either spelling, whether the session starts there or moves there.
func TestAFolderInTheGitDirIsNotNarrowedTo(t *testing.T) {
	requireGit(t)
	for name, repository := range map[string]func(*testing.T, string, HostFacts) (string, HostFacts){
		"git dir": func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gittest.Run(t, home, "worktree", "add", "-q", filepath.Join(base, "lane"))
			return home, facts
		},
		"linked git dir": linkedGitDirRepository,
	} {
		t.Run(name, func(t *testing.T) {
			home, facts := repository(t, clean(t.TempDir()), HostFacts{})
			forEachSystem(t, facts, func(t *testing.T, facts HostFacts) {
				started := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, filepath.Join(home, "other"))
				for _, gitDir := range slices.Compact([]string{filepath.Join(home, ".git"), clean(filepath.Join(home, ".git"))}) {
					for _, folder := range []string{"", "hooks", "worktrees", "worktrees/lane"} {
						cwd := filepath.Join(gitDir, folder)
						for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
							if _, err := Resolve(SandboxPolicy{Mode: mode}, facts, cwd); err == nil {
								t.Errorf("%s starts in %s", mode, cwd)
							}
						}
						if _, err := started.ReRoot(cwd); err == nil {
							t.Errorf("a session in the folder moves to %s", cwd)
						}
					}
				}
			})
		})
	}
}

// A sandbox's private /tmp would hide the other files of a repository at /tmp
// itself, so a folder of one is narrowed to only without git data.
func TestAFolderOfARepositoryAtTmpGetsNoGitData(t *testing.T) {
	l := newLayout(MainCheckout, "/var/empty", "/tmp/.git", "/tmp/.git")
	l.WorktreeRoot, l.pointer = "/tmp", "/tmp/.git"
	if got := l.narrowedTo("/tmp/folder", ModeWorkspaceWrite); got.WorktreeRoot != "/tmp" {
		t.Errorf("workspace-write: the workspace is %s", got.WorktreeRoot)
	}
	if got := l.narrowedTo("/tmp/folder", ModeRestricted); got.WorktreeRoot != "/tmp/folder" || got.Kind != NonGit {
		t.Errorf("restricted: the workspace is %s, kind %v", got.WorktreeRoot, got.Kind)
	}
}

// A folder that holds the git dir, a link on the way to it, or a git file the
// narrowed layout would not protect is not narrowed to. A folder beside it still is.
func TestAFolderHoldingGitDataIsNotNarrowedTo(t *testing.T) {
	requireGit(t)
	both := []Mode{ModeWorkspaceWrite, ModeRestricted}
	for name, tc := range map[string]struct {
		repository func(*testing.T, string, HostFacts) (string, HostFacts)
		refused    []Mode
	}{
		"the git dir": {linkedGitDirRepository, both},
		"a config include": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gittest.Run(t, home, "config", "include.path", "../proj/included")
			return home, facts
		}, []Mode{ModeRestricted}},
		"a config include of a linked config": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			config, shared := filepath.Join(home, ".git", "config"), filepath.Join(base, "shared.cfg")
			gittest.Run(t, home, "config", "include.path", "../proj/included")
			if err := os.Rename(config, shared); err != nil {
				t.Fatal(err)
			}
			symlink(t, shared, config)
			return home, facts
		}, []Mode{ModeRestricted}},
		"a link on the way to the git dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gitDir := filepath.Join(home, "home.git")
			if err := os.Rename(filepath.Join(home, ".git"), gitDir); err != nil {
				t.Fatal(err)
			}
			symlink(t, gitDir, filepath.Join(home, "proj", "to-git"))
			symlink(t, filepath.Join(home, "proj", "to-git"), filepath.Join(home, ".git"))
			return home, facts
		}, both},
		"a linked worktree's common dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			main := filepath.Join(home, "proj", "main")
			if err := os.Rename(filepath.Join(home, ".git"), filepath.Join(base, "moved.git")); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, base, "init", "-q", main)
			gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
			lane := filepath.Join(base, "lane")
			gittest.Run(t, main, "worktree", "add", "-q", lane)
			if err := os.Rename(filepath.Join(lane, ".git"), filepath.Join(home, ".git")); err != nil {
				t.Fatal(err)
			}
			return home, facts
		}, both},
		"a link on the way to a linked worktree's git dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gittest.Run(t, home, "worktree", "add", "-q", filepath.Join(base, "lane"))
			main := filepath.Join(home, "main.git")
			if err := os.Rename(filepath.Join(home, ".git"), main); err != nil {
				t.Fatal(err)
			}
			symlink(t, main, filepath.Join(home, "proj", "to-git"))
			pointer := filepath.Join(home, "proj", "to-git", "worktrees", "lane")
			if err := os.WriteFile(filepath.Join(home, ".git"), []byte("gitdir: "+pointer+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return home, facts
		}, both},
		"a submodule's git dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gitDir := filepath.Join(home, "proj", "super", ".git", "modules", "home")
			if err := os.MkdirAll(filepath.Dir(gitDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(home, ".git"), gitDir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return home, facts
		}, both},
	} {
		t.Run(name, func(t *testing.T) {
			home, facts := tc.repository(t, clean(t.TempDir()), HostFacts{})
			forEachSystem(t, facts, func(t *testing.T, facts HostFacts) {
				for _, mode := range both {
					_, err := Resolve(SandboxPolicy{Mode: mode}, facts, filepath.Join(home, "proj"))
					if refused := err != nil; refused != slices.Contains(tc.refused, mode) {
						t.Errorf("%s in the folder that holds it: %v", mode, err)
					}
					mustResolve(t, SandboxPolicy{Mode: mode}, facts, filepath.Join(home, "other"))
				}
			})
		})
	}
}

// testNarrowedFolderCommits runs git in a folder of a repository that holds the
// state: files under the folder commit, the rest of the repository, the state, and
// git's config and hooks stay as they are.
func testNarrowedFolderCommits(t *testing.T, base string, facts HostFacts) {
	home, facts := homeRepository(t, base, facts)
	config, err := os.ReadFile(filepath.Join(home, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, filepath.Join(home, "proj"))
	out, err := confineAndRun(t, w, filepath.Join(home, "proj"), `
		set -e
		echo two > tracked; echo new > added
		git add -A && git -c user.name=t -c user.email=t@example.com commit -q -m two
		set +e
		echo x > ../other/tracked
		echo x > ../added
		echo x > ../.local/state/evener/added
		echo x >> ../.git/config
		echo x > ../.git/hooks/post-commit
		git status --porcelain`)
	if err != nil {
		t.Fatalf("git in the folder failed: %v\n%s", err, out)
	}
	if got := strings.Fields(gittest.Run(t, home, "show", "--name-only", "--format=", "HEAD")); !slices.Equal(got, []string{"proj/added", "proj/tracked"}) {
		t.Errorf("the commit holds %v\n%s", got, out)
	}
	for name, want := range map[string]string{"other/tracked": "one\n", ".git/config": string(config)} {
		if got, err := os.ReadFile(filepath.Join(home, name)); err != nil || string(got) != want {
			t.Errorf("%s changed: %q, %v", name, got, err)
		}
	}
	for _, name := range []string{"added", ".local/state/evener/added", ".git/hooks/post-commit"} {
		if _, err := os.Lstat(filepath.Join(home, name)); !os.IsNotExist(err) {
			t.Errorf("%s was created: %v", name, err)
		}
	}
}
