package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
)

// worktreeRemovalControl returns a control environment allowed to perform the
// descriptor-safe host removal checks (CheckWorktreeRemovable, RemoveWorktree)
// for lanePath, which must be backed by a verified Evener sidecar sc loaded
// from metaDir. A lane inside mainRoot already has write access and returns
// control unchanged (granting a path inside the checkout could follow a symlink
// created by a sandboxed command). Read-only sandboxes are never widened. Only
// an Evener-managed lane outside mainRoot whose holder directory matches a
// trusted project worktree directory borrows a scoped UseControlPolicy grant
// over that holder; the caller must call done(). No shell or git subprocess
// runs with the returned environment.
// managedLaneHolder validates that lanePath is an Evener-managed lane outside
// mainRoot under one of the project's trusted worktree directories and returns
// that holder directory.
func (s *Session) managedLaneHolder(mainRoot, metaDir, lanePath string, sc worktree.Sidecar) (cleanLane, holder string, ok bool) {
	cleanLane = filepath.Clean(lanePath)
	if identifier.PathUnder(cleanLane, mainRoot) || identifier.PathUnder(worktree.CanonicalOrClean(cleanLane), worktree.CanonicalOrClean(mainRoot)) {
		return "", "", false
	}
	if worktree.ValidateName(sc.Name) != nil || worktree.CanonicalOrClean(sc.OriginalRoot) != worktree.CanonicalOrClean(mainRoot) {
		return "", "", false
	}
	holder, ok = strings.CutSuffix(cleanLane, string(filepath.Separator)+filepath.FromSlash(sc.Name))
	if !ok || holder == "" {
		return "", "", false
	}
	recordsDir := worktree.CanonicalOrClean(filepath.Dir(metaDir))
	recordsRoot := filepath.Dir(recordsDir)
	project := identifier.Project{ID: filepath.Base(recordsDir), CanonicalPath: worktree.CanonicalOrClean(mainRoot)}
	holder, ok = s.trustedWorktreeHolder(holder, recordsRoot, recordsDir, project)
	if !ok {
		return "", "", false
	}
	return cleanLane, holder, true
}

func (s *Session) worktreeRemovalControl(control *execenv.LocalExecutionEnvironment, metaDir, lanePath string, sc worktree.Sidecar) (*execenv.LocalExecutionEnvironment, func()) {
	noop := func() {}
	if control == nil || !sandboxed(control) || control.Sandbox.Mode == sandbox.ModeReadOnly {
		return control, noop
	}
	mainRoot := control.WorkingDirectory()
	_, holder, ok := s.managedLaneHolder(mainRoot, metaDir, lanePath, sc)
	if !ok {
		return control, noop
	}
	return borrowWorktreeRemovalControl(control, mainRoot, holder)
}

// worktreeRemovalControlForHolder borrows a scoped control policy over holder
// for a record-less entry already verified to live directly under Evener's
// managed recordsDir (sweep 3 registry hygiene).
func (s *Session) worktreeRemovalControlForHolder(control *execenv.LocalExecutionEnvironment, lanePath, holder string) (*execenv.LocalExecutionEnvironment, func()) {
	noop := func() {}
	if control == nil || !sandboxed(control) || control.Sandbox.Mode == sandbox.ModeReadOnly {
		return control, noop
	}
	mainRoot := control.WorkingDirectory()
	cleanLane := filepath.Clean(lanePath)
	if identifier.PathUnder(cleanLane, mainRoot) || identifier.PathUnder(worktree.CanonicalOrClean(cleanLane), worktree.CanonicalOrClean(mainRoot)) {
		return control, noop
	}
	if fi, err := os.Lstat(holder); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
		return control, noop
	}
	return borrowWorktreeRemovalControl(control, mainRoot, holder)
}

// trustedWorktreeHolder reports whether holder names one of the project's
// trusted managed worktree directories (the default state-root holder, the
// legacy records directory, or the configured absolute worktree_dir outside
// the main checkout), without following a symlink at holder itself, and
// returns its resolved-parent path so descriptor-safe removal matches git's
// resolved gitdir pointer even when the configured worktree_dir base is a
// symlink.
func (s *Session) trustedWorktreeHolder(holder, recordsRoot, recordsDir string, project identifier.Project) (string, bool) {
	if fi, err := os.Lstat(holder); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
		return "", false
	}
	holderKey := filepath.Join(worktree.CanonicalOrClean(filepath.Dir(holder)), filepath.Base(holder))
	defaultDir, _ := worktree.CreationDir(recordsRoot, project, "")
	candidates := []string{defaultDir, recordsDir}
	if s.cfg.WorktreeDir != "" {
		if configuredDir, err := worktree.CreationDir(recordsRoot, project, s.cfg.WorktreeDir); err == nil &&
			!identifier.PathUnder(configuredDir, project.CanonicalPath) {
			candidates = append(candidates, configuredDir)
		}
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Lstat(c); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
			continue
		}
		if holderKey == filepath.Join(worktree.CanonicalOrClean(filepath.Dir(c)), filepath.Base(c)) {
			return holderKey, true
		}
	}
	return "", false
}

func borrowWorktreeRemovalControl(control *execenv.LocalExecutionEnvironment, mainRoot, holder string) (*execenv.LocalExecutionEnvironment, func()) {
	granted := control.WithWorkingDirectory(mainRoot)
	if err := granted.SandboxReRootError(); err != nil {
		endEnvironmentScratch(granted)
		return control, func() {}
	}
	if err := granted.UseControlPolicy(mainRoot, holder); err != nil {
		endEnvironmentScratch(granted)
		return control, func() {}
	}
	return granted, func() { endEnvironmentScratch(granted) }
}

// worktreeLaneReadRunner returns a GitRunner that grants read-only visibility
// of lanePath (never its parent holder and never write access) when a
// restricted control env — or a workspace-write control env inspecting a lane
// under a Bubblewrap private mount (/tmp or /dev/shm) — must run read-only
// `git -C <lanePath>` inspection checks (status, rev-parse, ls-files, rev-list)
// on an Evener-managed lane outside mainRoot. All other commands continue
// through run so cache invalidation stays coherent. In unsandboxed mode and for
// workspace-write lanes outside /tmp and /dev/shm it returns run unchanged with
// zero extra clones.
func (s *Session) worktreeLaneReadRunner(ctx context.Context, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, metaDir, lanePath string, sc worktree.Sidecar) (worktree.GitRunner, func()) {
	noop := func() {}
	if control == nil || !sandboxed(control) || control.Sandbox.Mode == sandbox.ModeReadOnly {
		return run, noop
	}
	mainRoot := control.WorkingDirectory()
	cleanLane, resolvedHolder, ok := s.managedLaneHolder(mainRoot, metaDir, lanePath, sc)
	if !ok {
		return run, noop
	}
	resolvedLane := filepath.Join(resolvedHolder, filepath.FromSlash(sc.Name))
	hiddenPrivateMount := control.Sandbox.Mode == sandbox.ModeWorkspaceWrite &&
		(identifier.PathUnder(resolvedLane, "/tmp") || identifier.PathUnder(resolvedLane, "/dev/shm"))
	if control.Sandbox.Mode != sandbox.ModeRestricted && !hiddenPrivateMount {
		return run, noop
	}
	if err := filecheck.SymlinkErrorDeep(resolvedLane, resolvedHolder); err != nil {
		return run, noop
	}
	if fi, err := os.Lstat(resolvedLane); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return run, noop
	}
	readControl := control.WithWorkingDirectory(mainRoot)
	if err := readControl.SandboxReRootError(); err != nil {
		endEnvironmentScratch(readControl)
		return run, noop
	}
	if err := readControl.UseControlPolicy(mainRoot); err != nil {
		endEnvironmentScratch(readControl)
		return run, noop
	}
	if err := readControl.UseControlReadRoots(resolvedLane); err != nil {
		endEnvironmentScratch(readControl)
		return run, noop
	}
	readRun := s.newWorktreeGitRunner(ctx, readControl)
	wrapped := func(args ...string) (string, error) {
		if len(args) >= 2 && args[0] == "-C" {
			argPath := filepath.Clean(args[1])
			if argPath == cleanLane || argPath == resolvedLane {
				rewritten := append([]string{"-C", resolvedLane}, args[2:]...)
				return readRun(rewritten...)
			}
		}
		if len(args) >= 3 && args[0] == "worktree" && args[1] == "unlock" {
			argPath := filepath.Clean(args[2])
			if argPath == cleanLane || argPath == resolvedLane {
				rewritten := append([]string{"worktree", "unlock", resolvedLane}, args[3:]...)
				return run(rewritten...)
			}
		}
		return run(args...)
	}
	return wrapped, func() { endEnvironmentScratch(readControl) }
}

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
	entry, registered := worktree.RegistryEntry(mainRoot, lanePath)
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
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil {
		return fmt.Errorf("looking for worktrees inside %s: %w", lanePath, err)
	}
	lane := worktree.CanonicalOrClean(lanePath)
	for _, e := range porcelain {
		if path := worktree.CanonicalOrClean(e.Path); path == lane || !identifier.PathUnder(path, lane) {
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
	if worktree.UnderManagedDir(lanePath, sc.OriginalRoot) && worktree.DirectoryExists(sc.OriginalRoot) {
		return nil
	}
	holder, ok := strings.CutSuffix(lanePath, string(filepath.Separator)+filepath.FromSlash(sc.Name))
	if !ok {
		holder = filepath.Dir(lanePath)
	}
	if worktree.DirectoryExists(holder) {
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
		porcelain, listErr := worktree.ReadPorcelain(run)
		if _, registered := worktree.EntryAt(porcelain, lanePath); listErr != nil || registered {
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
	if err := granted.UseControlPolicy(mainRoot, filepath.Dir(worktree.CanonicalOrClean(lanePath))); err != nil {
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
