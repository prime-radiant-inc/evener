package cmdutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
)

// ErrLegacySerfData identifies a launch stopped by a Serf config or state
// directory that has not been migrated to Evener's.
var ErrLegacySerfData = errors.New("legacy Serf data")

// CheckLegacyDataDirs reports stranded legacy data without creating anything.
// Read-only commands can use it directly. Commands that write config use
// EnsureUserConfigDirs, which runs this check before creating directories.
//
// cmd/evener-migrate treats an existing destination as "already migrated"
// and silently skips it. If any Evener binary runs before the user runs
// evener migrate, EnsureUserConfigDirs (and the hub's own state-root
// mkdir, right behind it) would create an empty replacement XDG directory
// first, and the user's real legacy data would then be stranded forever
// with no error ever surfacing. This check runs before any of those
// directories are created, so it can catch the condition while it's still
// fixable.
//
// It checks four locations:
//   - the XDG config root (~/.config/serf → ~/.config/evener)
//   - the XDG state root (~/.local/state/serf → ~/.local/state/evener)
//   - the legacy home root (~/.serf), which pre-rename held the files
//     userdirs.HomeRootFiles names
//   - the interim home root (~/.evener), the post-rename/pre-consolidation
//     location for the same files
//
// The first two are whole-directory comparisons (their contents move as a
// unit and nothing else populates the destination first). The home-root
// checks cannot use the same directory-level comparison: both
// ~/.config/evener and ~/.local/state/evener legitimately pre-exist for
// unrelated content (skills/plugins; auth/continuation/projects state)
// on any machine that has used Evener before, so their mere existence is
// not evidence the home-root files were migrated. Checking for the known
// home-root filenames still present in ~/.serf or ~/.evener is the signal
// that doesn't false-positive on that pre-existing content.
//
// Per-project .serf directories are not checked: that migration is opt-in,
// run by the user from a project root when ready, not something a binary
// launch should block on.
func CheckLegacyDataDirs() error {
	home, err := userdirs.HomeDir()
	if err != nil {
		return nil //nolint:nilerr // no home directory to compare against; the state and config root resolvers report this case themselves, so do not error here too
	}

	type pair struct {
		legacy, target string
	}
	var pairs []pair

	configBase := userdirs.ConfigHome(envvars.XDGConfigHome.Getenv(), func() (string, error) { return home, nil })
	pairs = append(pairs, pair{
		legacy: filepath.Join(configBase, "serf"),
		target: filepath.Join(configBase, "evener"),
	})

	stateBase, err := userdirs.StateHome(envvars.XDGStateHome.Getenv(), func() (string, error) { return home, nil })
	if err != nil {
		return err
	}
	pairs = append(pairs, pair{
		legacy: filepath.Join(stateBase, "serf"),
		target: filepath.Join(stateBase, "evener"),
	})

	for _, p := range pairs {
		if _, err := os.Lstat(p.legacy); err != nil {
			continue // no legacy data at this location
		}
		if _, err := os.Lstat(p.target); err == nil {
			continue // already migrated (or the user created it deliberately)
		}
		return fmt.Errorf(
			"found %w at %s, not yet migrated to %s: run 'evener migrate' before continuing, or create %s yourself to start fresh without migrating",
			ErrLegacySerfData, p.legacy, p.target, p.target)
	}

	for _, root := range []string{
		filepath.Join(home, ".serf"),
		filepath.Join(home, ".evener"),
	} {
		if name, found := firstUnmigratedHomeRootFile(root); found {
			return fmt.Errorf(
				"found unmigrated Evener data at %s (e.g. %s): run 'evener migrate' before continuing, or remove %s yourself to start fresh without migrating",
				root, filepath.Join(root, name), root)
		}
	}
	return nil
}

// firstUnmigratedHomeRootFile reports the first userdirs.HomeRootFiles entry still
// present directly under root, if any.
func firstUnmigratedHomeRootFile(root string) (string, bool) {
	for _, hf := range userdirs.HomeRootFiles {
		if _, err := os.Lstat(filepath.Join(root, hf.Name)); err == nil {
			return hf.Name, true
		}
	}
	return "", false
}
