package userdirs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrStateRootNotOwned reports a state root that belongs to another account.
// Evener refuses to keep its state there rather than share it.
var ErrStateRootNotOwned = errors.New("state root is owned by another user")

// EnsurePrivateStateRoot makes root an owner-only directory before Evener
// keeps state in it. A missing root is created 0700. An existing root the
// current user owns is tightened to 0700 when it grants group or other
// access; its contents keep their modes, since the root alone decides who can
// reach them. A root another account owns is refused with
// ErrStateRootNotOwned.
func EnsurePrivateStateRoot(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create state root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("stat state root: %w", err)
	}
	if !ownedByCurrentUser(info) {
		return fmt.Errorf("%w: %s", ErrStateRootNotOwned, root)
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := os.Chmod(root, info.Mode().Perm()&0o700); err != nil {
		return fmt.Errorf("make state root %s owner-only: %w", root, err)
	}
	return nil
}

// EnsurePrivateSessionStateRoot makes the state root a session's state dir
// belongs to owner-only: <stateHome>/evener for a project bucket, or the state
// dir itself when it was chosen explicitly. An empty state dir is an
// unpersisted session, which has no state root.
func EnsurePrivateSessionStateRoot(stateDir string) error {
	if stateDir == "" {
		return nil
	}
	root := stateDir
	if home := StateHomeForBucketDir(stateDir); home != "" {
		root = filepath.Join(home, "evener")
	}
	return EnsurePrivateStateRoot(root)
}
