package mcpprobe

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
)

// AnchorRelativeCommands anchors relative stdio commands at dir, the selected
// working directory, so probing a project's ./bin/server checks that checkout
// instead of the invoking process's cwd. Bare command names keep PATH lookup
// and absolute paths stay as written.
func AnchorRelativeCommands(configs []mcpconfig.ServerConfig, dir string) []mcpconfig.ServerConfig {
	probeConfigs := slices.Clone(configs)
	for i := range probeConfigs {
		cfg := &probeConfigs[i]
		if cfg.Type != "" && cfg.Type != "stdio" {
			continue
		}
		if cfg.Command == "" || filepath.IsAbs(cfg.Command) || !strings.ContainsRune(cfg.Command, filepath.Separator) {
			continue
		}
		cfg.Command = filepath.Join(dir, cfg.Command)
	}
	return probeConfigs
}

// LaunchLookupPath resolves bare stdio command names against the launch
// environment's PATH, anchoring relative and empty PATH entries to dir, the
// selected working directory, so a project-local bin directory is checked in
// the checkout being inspected. Absolute PATH entries stay as written and
// direct executable checks keep the launcher's rules for commands expressed as
// paths. A match through a relative or empty entry is reported as exec.ErrDot,
// matching the launcher's rejection of an executable found relative to the
// working directory.
func LaunchLookupPath(launchPath, dir string) func(string) (string, error) {
	entries := filepath.SplitList(launchPath)
	return func(name string) (string, error) {
		if name == "" || strings.ContainsRune(name, filepath.Separator) {
			return exec.LookPath(name)
		}
		for _, entry := range entries {
			if entry == "" {
				entry = "."
			}
			relative := !filepath.IsAbs(entry)
			lookupDir := entry
			if relative {
				// The lookup searches absolute directories only, and dir may be
				// relative to this process.
				anchored, err := filepath.Abs(filepath.Join(dir, entry))
				if err != nil {
					return "", &exec.Error{Name: name, Err: err}
				}
				lookupDir = anchored
			}
			resolved, ok := execenv.LookPathInPathValue(name, lookupDir)
			if !ok {
				continue
			}
			if relative {
				return "", &exec.Error{Name: name, Err: exec.ErrDot}
			}
			return resolved, nil
		}
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
}
