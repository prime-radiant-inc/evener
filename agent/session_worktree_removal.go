package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

// sandboxed reports whether env confines the commands it runs, git included.
func sandboxed(env *execenv.LocalExecutionEnvironment) bool {
	return env.Sandbox != nil && env.Sandbox.Enforced()
}

// requireRemovableLane reports what would stop removeLane whatever is forced, for
// a caller to learn before it gives anything up for the removal.
func requireRemovableLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string) error {
	if err := requireNoNestedWorktree(run, lanePath); err != nil {
		return err
	}
	if err := requireLaneNamesItsEntry(control.WorkingDirectory(), lanePath); err != nil {
		return err
	}
	if !sandboxed(control) {
		return nil
	}
	if err := control.CheckWorktreeRemovable(lanePath); err != nil {
		return fmt.Errorf("the sandbox cannot remove the worktree %s, so remove it from an unsandboxed session: %w", lanePath, err)
	}
	return nil
}

// requireLaneNamesItsEntry refuses a lane whose .git file does not name the entry
// that git's registry has for it: git does not remove such a worktree.
func requireLaneNamesItsEntry(mainRoot, lanePath string) error {
	entry, registered := worktreeRegistryEntry(mainRoot, lanePath)
	if _, err := os.Lstat(lanePath); os.IsNotExist(err) || !registered {
		return nil
	}
	pointer, err := identifier.ReadGitPointerFile(filepath.Join(lanePath, ".git"))
	if target, _ := identifier.PointerTarget(string(pointer), lanePath); err != nil || identifier.ResolveClean(target) != entry {
		return fmt.Errorf("the .git file of the worktree %s does not name it, so git will not remove it; git worktree repair, run without a path in the main checkout, restores that file", lanePath)
	}
	return nil
}

// requireNoNestedWorktree refuses a lane that another worktree is inside. That one
// has work and an owner of its own, and git would delete it along with the lane:
// in an ignored directory not even git status mentions it. One whose directory is
// already gone holds nothing.
func requireNoNestedWorktree(run worktree.GitRunner, lanePath string) error {
	porcelain, err := readWorktreePorcelain(run)
	if err != nil {
		return fmt.Errorf("looking for worktrees inside %s: %w", lanePath, err)
	}
	lane := canonicalOrClean(lanePath)
	for _, e := range porcelain {
		if path := canonicalOrClean(e.Path); path == lane || !identifier.PathUnder(path, lane) {
			continue
		}
		if _, err := os.Lstat(e.Path); !os.IsNotExist(err) {
			return fmt.Errorf("another worktree, %s, is inside %s; remove that one first", e.Path, lanePath)
		}
	}
	return nil
}

// laneOutOfReach explains why the worktree of sc, with nothing at lanePath, may
// still exist, or is nil. On a disk that is not mounted, or under a state directory
// that moved, the directory holding it is missing as well; a deleted worktree leaves
// that directory behind. In a main checkout that is there, a missing directory was
// deleted too, as git clean does.
func laneOutOfReach(sc worktree.Sidecar, lanePath string) error {
	if _, err := os.Lstat(lanePath); !os.IsNotExist(err) {
		return nil
	}
	if isUnderManagedDir(lanePath, sc.OriginalRoot) && directoryExists(sc.OriginalRoot) {
		return nil
	}
	holder, ok := strings.CutSuffix(lanePath, string(filepath.Separator)+filepath.FromSlash(sc.Name))
	if !ok {
		holder = filepath.Dir(lanePath)
	}
	if directoryExists(holder) {
		return nil
	}
	return fmt.Errorf("%s is missing, so the worktree %s may be out of reach rather than deleted", holder, sc.Name)
}

// removeLane deletes the worktree at lanePath and git's registry entry for it.
// It succeeds when git has no such worktree, whoever removed it, and warning then
// says if files are left where it was. Without force it refuses what git would:
// uncommitted changes and initialized submodules.
//
// A sandboxed session deletes them itself. The sandbox keeps the entry's pointer
// files read-only, so git there would delete the lane, drop it from its list and
// then fail, leaving a broken entry.
func removeLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string, force bool) (warning string, err error) {
	if sandboxed(control) {
		return "", control.RemoveWorktree(lanePath, func(entryPath string) error {
			if force {
				return nil
			}
			return requireNothingToLose(run, lanePath, entryPath)
		})
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	if _, err := run(append(args, "--", lanePath)...); err != nil {
		// git drops a worktree from its list even when it could not delete every
		// file, and does not find it a second time.
		porcelain, listErr := readWorktreePorcelain(run)
		if _, registered := porcelainEntryAt(porcelain, lanePath); listErr != nil || registered {
			return "", errors.Join(err, listErr)
		}
	}
	if _, err := os.Lstat(lanePath); !os.IsNotExist(err) {
		return fmt.Sprintf("Git could not delete everything in %s; delete the rest by hand.", lanePath), nil
	}
	return "", nil
}

// removeFreshLane is removeLane for a lane a failed operation added. It can run
// long after that, so it too leaves a lane that another worktree is inside.
// A sandboxed session's create may write a lane outside the main checkout, so its
// rollback may delete one: it borrows write access to the lane's parent for the
// removal, which runs no command. Inside the checkout it needs none, and granting
// a path there could follow a link a command made.
func removeFreshLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string) (warning string, err error) {
	if err := requireNoNestedWorktree(run, lanePath); err != nil {
		return "", err
	}
	mainRoot := control.WorkingDirectory()
	if !sandboxed(control) || identifier.PathUnder(lanePath, mainRoot) {
		return removeLane(run, control, lanePath, true)
	}
	granted := control.WithWorkingDirectory(mainRoot)
	defer endEnvironmentScratch(granted)
	if err := granted.SandboxReRootError(); err != nil {
		return "", err
	}
	if err := granted.UseControlPolicy(mainRoot, filepath.Dir(canonicalOrClean(lanePath))); err != nil {
		return "", err
	}
	return removeLane(run, granted, lanePath, true)
}

// requireNothingToLose is git's own check before an unforced removal of the
// worktree at lanePath, whose registry entry is at entryPath.
func requireNothingToLose(run worktree.GitRunner, lanePath, entryPath string) error {
	clean, offending, err := worktree.CleanTree(run, lanePath)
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
