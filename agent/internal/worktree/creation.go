package worktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/sandbox"
)

// PrepareCreation readies a reserved name for an atomic, locked git worktree
// add. The caller supplies a control environment rooted at the main checkout.
// After a failed add, discard the empty lane only once git has been reconciled.
func (m Index) PrepareCreation(control *execenv.LocalExecutionEnvironment, name string, ev LockEvent) (discard func(), err error) {
	lanePath := m.CreationPath(name)
	if m.configured && m.inCheckout {
		if err := m.prepareCheckoutDir(control, control.WorkingDirectory(), lanePath); err != nil {
			return nil, fmt.Errorf("prepare worktree_dir: %w", err)
		}
	}
	if Decide(ev, Unlocked) != ActAtomicAddLock {
		return nil, errors.New("internal error: create is not an atomic-add-lock event")
	}
	if err := os.MkdirAll(filepath.Dir(lanePath), 0o755); err != nil {
		return nil, fmt.Errorf("create worktree parent dir: %w", err)
	}
	return m.grantWorktreeCreation(control, name)
}

// prepareCheckoutDir readies the creation directory, inside the main checkout at
// checkout, for a worktree at lanePath. A link on the way there would send these
// writes, and the worktree, wherever it points, so it refuses one.
//
// It hides the directory with a .gitignore of its own, which ignores itself too,
// so the project's .gitignore is never edited. That is written whenever it is
// missing, unless the directory holds anything but recorded worktrees: that is
// not evener's to hide. It writes through files, under the sandbox's authority.
func (m Index) prepareCheckoutDir(files execenv.FileMutator, checkout, lanePath string) error {
	if err := filecheck.SymlinkErrorDeep(lanePath, checkout); err != nil {
		return err
	}
	if err := os.MkdirAll(m.CreateDir, 0o755); err != nil {
		return err
	}
	ignore := filepath.Join(m.CreateDir, ".gitignore")
	if _, err := os.Lstat(ignore); !os.IsNotExist(err) {
		return err
	}
	only, err := m.holdsOnlyWorktrees(m.CreateDir)
	if err != nil || !only {
		return err
	}
	return files.WriteFileRaw(ignore, []byte("*\n"), 0o644)
}

// grantWorktreeCreation lets a sandboxed control env add the worktree name
// in the creation directory when that is outside the main checkout. git runs
// the repository's checkout filters while adding, so the grant covers the new
// lane alone, never the directory other sessions' lanes share. The lane is made
// here, empty, because the sandbox can only bind a directory that exists;
// discard removes it again if the add fails. A directory inside the checkout is
// already writable, and granting it by path would follow a symlink a sandboxed
// command put there. Later lifecycle operations borrow a scoped holder grant
// solely for descriptor-safe host-side removal.
func (m Index) grantWorktreeCreation(control *execenv.LocalExecutionEnvironment, name string) (discard func(), err error) {
	discard = func() {}
	if control.Sandbox == nil || control.Sandbox.Mode == sandbox.ModeReadOnly || m.inCheckout {
		return discard, nil
	}
	// Only the configured directory may be a link; the project's directory
	// under it and the lane are opened without following any.
	lane, made, err := execenv.MakeEmptyDirBelow(filepath.Dir(m.CreateDir), filepath.Join(filepath.Base(m.CreateDir), name))
	if err != nil {
		return discard, fmt.Errorf("create worktree directory: %w", err)
	}
	if made {
		discard = func() { _ = os.Remove(lane) }
	}
	if err := control.UseControlPolicy(control.WorkingDirectory(), lane); err != nil {
		discard()
		return func() {}, err
	}
	return discard, nil
}
