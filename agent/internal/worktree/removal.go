package worktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/identifier"
)

// RequireLaneNamesItsEntry refuses a lane whose .git file does not name the
// entry that git's registry has for it: git does not remove such a worktree.
func RequireLaneNamesItsEntry(mainRoot, lanePath string) error {
	entry, registered := RegistryEntry(mainRoot, lanePath)
	if _, err := os.Lstat(lanePath); os.IsNotExist(err) || !registered {
		return nil
	}
	pointer, err := identifier.ReadGitPointerFile(filepath.Join(lanePath, ".git"))
	if target, _ := identifier.PointerTarget(string(pointer), lanePath); err != nil || identifier.ResolveClean(target) != entry {
		return fmt.Errorf("the .git file of the worktree %s does not name it, so git will not remove it; git worktree repair, run without a path in the main checkout, restores that file", lanePath)
	}
	return nil
}

// RequireNoNestedWorktree refuses a lane that another worktree is inside. That
// one has work and an owner of its own, and git would delete it along with the
// lane: in an ignored directory not even git status mentions it. One whose
// directory is already gone holds nothing.
func RequireNoNestedWorktree(run GitRunner, lanePath string) error {
	porcelain, err := ReadPorcelain(run)
	if err != nil {
		return fmt.Errorf("looking for worktrees inside %s: %w", lanePath, err)
	}
	lane := CanonicalOrClean(lanePath)
	for _, e := range porcelain {
		if path := CanonicalOrClean(e.Path); path == lane || !identifier.PathUnder(path, lane) {
			continue
		}
		if _, err := os.Lstat(e.Path); !os.IsNotExist(err) {
			return fmt.Errorf("another worktree, %s, is inside %s; remove that one first", e.Path, lanePath)
		}
	}
	return nil
}

// LaneOutOfReach explains why the worktree of sc, with nothing at lanePath, may
// still exist, or is nil. On a disk that is not mounted, or under a state
// directory that moved, the directory holding it is missing as well; a deleted
// worktree leaves that directory behind. In a main checkout that is there, a
// missing directory was deleted too, as git clean does.
func LaneOutOfReach(sc Sidecar, lanePath string) error {
	if _, err := os.Lstat(lanePath); !os.IsNotExist(err) {
		return nil
	}
	if UnderManagedDir(lanePath, sc.OriginalRoot) && DirectoryExists(sc.OriginalRoot) {
		return nil
	}
	holder, ok := strings.CutSuffix(lanePath, string(filepath.Separator)+filepath.FromSlash(sc.Name))
	if !ok {
		holder = filepath.Dir(lanePath)
	}
	if DirectoryExists(holder) {
		return nil
	}
	return fmt.Errorf("%s is missing, so the worktree %s may be out of reach rather than deleted", holder, sc.Name)
}

// RequireNothingToLose is git's own check before an unforced removal of the
// worktree at lanePath, whose registry entry is at entryPath.
func RequireNothingToLose(run GitRunner, lanePath, entryPath string) error {
	clean, offending, err := CleanTree(run, lanePath)
	if err != nil {
		return err
	}
	if !clean {
		return fmt.Errorf("%s has uncommitted changes:\n%s", lanePath, strings.Join(offending, "\n"))
	}
	submodules := errors.New("a worktree with initialized submodules is only removed by force")
	if _, err := os.Lstat(filepath.Join(entryPath, "modules")); !os.IsNotExist(err) {
		return errors.Join(submodules, err)
	}
	// A submodule can also keep its repository in the lane, where git status
	// says nothing about commits only it holds.
	staged, err := run("-C", lanePath, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(staged, "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		if !strings.HasPrefix(meta, "160000 ") { // a gitlink
			continue
		}
		if _, err := os.Lstat(filepath.Join(lanePath, path, ".git")); !os.IsNotExist(err) {
			return errors.Join(submodules, err)
		}
	}
	return nil
}
