package agent

import (
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
)

// prepareCheckoutDir readies the creation directory, inside the main checkout at
// checkout, for a worktree at lanePath. A link on the way there would send these
// writes, and the worktree, wherever it points, so it refuses one.
//
// It hides the directory with a .gitignore of its own, which ignores itself too,
// so the project's .gitignore is never edited. That is written whenever it is
// missing, unless the directory holds anything but recorded worktrees: that is
// not evener's to hide. It writes through files, under the sandbox's authority.
func prepareCheckoutDir(files execenv.FileMutator, owned worktree.Index, checkout, lanePath string) error {
	if err := filecheck.SymlinkErrorDeep(lanePath, checkout); err != nil {
		return err
	}
	if err := os.MkdirAll(owned.CreateDir, 0o755); err != nil {
		return err
	}
	ignore := filepath.Join(owned.CreateDir, ".gitignore")
	if _, err := os.Lstat(ignore); !os.IsNotExist(err) {
		return err
	}
	only, err := owned.HoldsOnlyWorktrees(owned.CreateDir)
	if err != nil || !only {
		return err
	}
	return files.WriteFileRaw(ignore, []byte("*\n"), 0o644)
}

// grantWorktreeCreation lets a sandboxed control env add the worktree name
// in owned's creation directory when that is outside the main checkout. git runs
// the repository's checkout filters while adding, so the grant covers the new
// lane alone, never the directory other sessions' lanes share. The lane is made
// here, empty, because the sandbox can only bind a directory that exists;
// discard removes it again if the add fails. A directory inside the checkout is
// already writable, and granting it by path would follow a symlink a sandboxed
// command put there. Later lifecycle operations borrow a scoped holder grant
// solely for descriptor-safe host-side removal via worktreeRemovalControl.
func grantWorktreeCreation(control *execenv.LocalExecutionEnvironment, mainRepoRoot string, owned worktree.Index, name string) (discard func(), err error) {
	discard = func() {}
	if control.Sandbox == nil || control.Sandbox.Mode == sandbox.ModeReadOnly || owned.InCheckout {
		return discard, nil
	}
	// Only the configured directory may be a link; the project's directory
	// under it and the lane are opened without following any.
	lane, made, err := execenv.MakeEmptyDirBelow(filepath.Dir(owned.CreateDir), filepath.Join(filepath.Base(owned.CreateDir), name))
	if err != nil {
		return discard, fmt.Errorf("create worktree directory: %w", err)
	}
	if made {
		discard = func() { _ = os.Remove(lane) }
	}
	if err := control.UseControlPolicy(mainRepoRoot, lane); err != nil {
		discard()
		return func() {}, err
	}
	return discard, nil
}
