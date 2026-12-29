package worktree

import "path/filepath"

// ReadPorcelain obtains a single snapshot of the registered worktrees.
func ReadPorcelain(run GitRunner) ([]PorcelainEntry, error) {
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	return ParsePorcelain(out), nil
}

// ReadEntry returns the zero entry for an unregistered path. Consumers
// checking occupancy treat this as unlocked, but must handle a failed read.
func ReadEntry(run GitRunner, path string) (PorcelainEntry, error) {
	entries, err := ReadPorcelain(run)
	if err != nil {
		return PorcelainEntry{}, err
	}
	entry, _ := EntryAt(entries, path)
	return entry, nil
}

// EntryAt finds the record of the worktree at path.
func EntryAt(porcelain []PorcelainEntry, path string) (PorcelainEntry, bool) {
	target := CanonicalOrClean(path)
	for _, e := range porcelain {
		if CanonicalOrClean(e.Path) == target {
			return e, true
		}
	}
	return PorcelainEntry{}, false
}

// CanonicalOrClean resolves path's symlinks, so git's resolved spelling and a
// recorded one compare equal (macOS /var and /private/var). A path whose last
// components are gone, or are a link to nowhere, keeps their names under its
// nearest parent that resolves: a deleted lane still compares equal to itself.
func CanonicalOrClean(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	clean := filepath.Clean(path)
	parent := filepath.Dir(clean)
	if parent == clean {
		return clean
	}
	return filepath.Join(CanonicalOrClean(parent), filepath.Base(clean))
}
