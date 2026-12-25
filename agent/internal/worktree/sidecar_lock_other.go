//go:build !unix

package worktree

// lockSidecars has no lock to take here: evener ships for unix platforms only.
func lockSidecars(string) (func(), error) {
	return func() {}, nil
}
