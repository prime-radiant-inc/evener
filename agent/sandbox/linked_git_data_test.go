//go:build linux || darwin

package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/identifier"
)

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
