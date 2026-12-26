package cmdutil

import (
	"fmt"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// EnsureUserConfigDirs creates the user-managed Evener extension directories.
// With no config root (userdirs.DefaultConfigRoot is empty) it creates none.
// Runtime state remains lazy and is created by the subsystem that writes it.
//
// It is the first side-effecting call in every product binary's startup
// (cmd/evener, cmd/evener-hub), so CheckLegacyDataDirs runs
// here, before anything creates a directory a stranded ~/.serf could be
// mistaken as already migrated into.
func EnsureUserConfigDirs() error {
	if err := CheckLegacyDataDirs(); err != nil {
		return err
	}
	root := userdirs.DefaultConfigRoot()
	if root == "" {
		return nil
	}
	for _, dir := range []string{
		root,
		userdirs.UserSkills(root),
		userdirs.PluginStore(root),
	} {
		if err := fsatomic.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create user config dir %s: %w", dir, err)
		}
	}
	return nil
}
