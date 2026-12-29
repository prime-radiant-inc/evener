package worktree

import (
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/identifier"
)

// A path must be strictly below the canonical project directory. A string
// prefix can also match another project whose ID starts with the same bytes.
func relPathUnderManagedDir(canonicalPath, projectDir string) (rel string, ok bool) {
	canonicalProjectDir := CanonicalOrClean(projectDir)
	r, err := filepath.Rel(canonicalProjectDir, canonicalPath)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return r, true
}

// UnderManagedDir reports whether canonicalPath lies strictly under projectDir.
func UnderManagedDir(canonicalPath, projectDir string) bool {
	_, ok := relPathUnderManagedDir(canonicalPath, projectDir)
	return ok
}

// ManagedEntry pairs a Git entry with its slash-separated name and an optional
// record. A nil Record means the worktree is unmanaged.
type ManagedEntry struct {
	PorcelainEntry
	Name   string
	Record *Sidecar
}

// RegistryEntry returns the directory where the repository at mainRoot
// keeps its state of the linked worktree at path. The entry may name the worktree
// by a path that has become a link to it, but only while no other entry does: a
// link in the place of another worktree is no evidence.
func RegistryEntry(mainRoot, path string) (entry string, ok bool) {
	commonDir := filepath.Join(mainRoot, ".git")
	if pointer, err := identifier.ReadGitPointerFile(commonDir); err == nil {
		// The main checkout of a submodule.
		if target, found := identifier.PointerTarget(string(pointer), mainRoot); found {
			commonDir = target
		}
	}
	commonDir = identifier.ResolveClean(commonDir)
	names := func(id, file string) string {
		content, err := identifier.ReadGitPointerFile(filepath.Join(commonDir, "worktrees", id, file))
		if err != nil {
			return ""
		}
		target := strings.TrimSpace(string(content))
		if !filepath.IsAbs(target) {
			target = filepath.Join(commonDir, "worktrees", id, target)
		}
		return filepath.Clean(target)
	}
	// laneOf is the worktree the entry id is for, as git spells it.
	laneOf := func(id string) string {
		lane, isDotGit := strings.CutSuffix(names(id, "gitdir"), string(filepath.Separator)+".git")
		if !isDotGit || identifier.ResolveClean(names(id, "commondir")) != commonDir {
			return ""
		}
		return lane
	}
	// git names an entry after the worktree's directory, with a number when that
	// name is taken.
	if id := filepath.Base(path); laneOf(id) == path {
		return filepath.Join(commonDir, "worktrees", id), true
	}
	entries, _ := os.ReadDir(filepath.Join(commonDir, "worktrees"))
	var linked []string
	for _, e := range entries {
		switch lane := laneOf(e.Name()); {
		case lane == "":
		case lane == path:
			return filepath.Join(commonDir, "worktrees", e.Name()), true
		case CanonicalOrClean(lane) == path:
			linked = append(linked, e.Name())
		}
	}
	if len(linked) != 1 {
		return "", false
	}
	return filepath.Join(commonDir, "worktrees", linked[0]), true
}

// MetaDir returns the sidecar directory for a project's worktree records.
func MetaDir(projectDir string) string { return filepath.Join(projectDir, ".meta") }

// CheckoutPresent reports whether the checkout has a .git file or directory.
func CheckoutPresent(lanePath string) bool {
	_, err := os.Stat(filepath.Join(lanePath, ".git"))
	return err == nil
}
