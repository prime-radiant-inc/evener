//go:build linux || darwin

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
		gittest.Run(t, cwd, "worktree", "add", "-q", lane)
		gittest.Run(t, lane, "config", "--worktree", "user.name", "one")
		return moveBehindLink(t, lane, filepath.Join(cwd, ".git", "worktrees", "lane", "config.worktree"), store)
	},
	".git pointer file": func(t *testing.T, base, store string) linkedGitFile {
		cwd, lane := fileLinkCheckout(t, base), filepath.Join(base, "lane")
		gittest.Run(t, cwd, "worktree", "add", "-q", lane)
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
// the workspace.
func forEachLinkedGitFile(t *testing.T, check func(t *testing.T, mode Mode, f linkedGitFile)) {
	requireGit(t)
	for name, prepare := range linkedGitFiles {
		for _, where := range []string{"inside", "outside"} {
			for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
				t.Run(name+"/"+where+"/"+mode.String(), func(t *testing.T) {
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
					check(t, mode, f)
				})
			}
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

// checkLinkedGitFilesKeepTheirPlace runs commands in a session whose git files
// are links: ordinary ones run, and none changes a link, the file it leads to
// or a folder above either. A link changed since refuses the next command.
func checkLinkedGitFilesKeepTheirPlace(t *testing.T, facts HostFacts) {
	forEachLinkedGitFile(t, func(t *testing.T, mode Mode, f linkedGitFile) {
		w := grantWrapper(t, facts, f.policy(mode), f.cwd)
		if out, err := confineAndRun(t, w, f.cwd, "echo made > made && cat made"); err != nil || !strings.Contains(out, "made") {
			t.Fatalf("an ordinary command: %v: %s", err, out)
		}
		held := []string{f.link, f.place}
		if between := filepath.Join(f.cwd, "between"); isSymlink(between) {
			held = append(held, between)
		}
		target, before := readLink(t, f.link), readAll(t, f.place)
		for _, p := range held {
			dir := filepath.Dir(p)
			for _, script := range []string{
				"echo '#' >> '" + p + "'",
				"rm -f '" + p + "'",
				"mv '" + p + "' '" + f.cwd + "/taken'",
				"echo '#' > '" + f.cwd + "/new' && mv -f '" + f.cwd + "/new' '" + p + "'",
				"ln -sfn /nonexistent '" + p + "'",
				"mv '" + dir + "' '" + dir + ".moved'",
			} {
				out, _ := confineAndRun(t, w, f.cwd, script)
				if physicalLanding(f.link) != physicalLanding(f.place) && physicalLanding(f.link) != filepath.Dir(f.place) ||
					readLink(t, f.link) != target || readAll(t, f.place) != before {
					t.Fatalf("%s changed what git reads: %s", script, out)
				}
			}
		}
		relink(t, filepath.Join(f.cwd, "made"), f.link)
		out, err := confineAndRun(t, w, f.cwd, "echo ran")
		requirePolicyRefusal(t, err)
		if strings.Contains(out, "ran") || !strings.Contains(err.Error(), f.link) || !strings.Contains(err.Error(), target) {
			t.Errorf("a changed link: %v, output %q; want a refusal naming %s and %s", err, out, f.link, target)
		}
		relink(t, target, f.link)
		if out, err := confineAndRun(t, w, f.cwd, "true"); err != nil {
			t.Errorf("the recorded link is back, yet a command is refused: %v: %s", err, out)
		}
	})
}

func readLink(t *testing.T, path string) string {
	t.Helper()
	target, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("the link is gone: %v", err)
	}
	return target
}

func readAll(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the file is gone: %v", err)
	}
	return string(data)
}

// A Seatbelt session starts with a git file behind a link. Its profile denies
// writing every link and the file, and a changed link refuses the next command
// and every policy derived from the session.
func TestSeatbeltSessionsStartWithLinkedGitFiles(t *testing.T) {
	forEachLinkedGitFile(t, func(t *testing.T, mode Mode, f linkedGitFile) {
		w := grantWrapper(t, hostWithHome(t, "darwin"), f.policy(mode), f.cwd)
		rp := w.Policy()
		text, params := SeatbeltPolicy(rp, w.SessionDirs(), identifier.ResolveClean)
		inWorktrees := filepath.Base(filepath.Dir(filepath.Dir(f.link))) == "worktrees" // the scoped rule holds these
		for _, p := range []string{f.link, f.place} {
			if !slices.Contains(rp.Git.ProtectedPaths, p) {
				t.Errorf("%s is writable by the file tools", p)
			}
			if !writeDenied(text, params, p) && !(p == f.link && inWorktrees) {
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
	})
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

// Bubblewrap cannot hold a link in place, so a session whose git files are links
// is refused there, naming the link and where it leads.
func TestBubblewrapSessionsRefuseLinkedGitFiles(t *testing.T) {
	forEachLinkedGitFile(t, func(t *testing.T, mode Mode, f linkedGitFile) {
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
	})
}

// hostWithHome is a host of the given system with a home of its own.
func hostWithHome(t *testing.T, goos string) HostFacts {
	t.Helper()
	facts := narrowTestFacts(goos)
	facts.Home = clean(t.TempDir())
	return facts
}
