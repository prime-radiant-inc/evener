package plugins

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	agentplugin "primeradiant.com/evener/agent/plugin"
)

var pluginLoad = agentplugin.Load

// ReadStamp is the (path, stat) identity of one validation input whose state
// can change Broken, including the class of a failed stat. ListWithReadSet
// carries each plugin's recorded read set beside Broken so the hub's notices
// gate can key its cached answer on what validation read.
type ReadStamp = agentplugin.ReadStamp

// validatePluginDir returns nil iff the plugin at dir loads cleanly — manifest
// plus every component (agents, commands, hooks, mcp, skills) parses. It reuses
// the exact loader the session uses, so "installs" and "loads" agree. A session
// runs a plugin around a component file it skips, but installing or upgrading
// to a revision with one is refused, which keeps the working revision in place.
func validatePluginDir(dir string) error {
	instance, err := pluginLoad(dir)
	if err != nil {
		return err
	}
	return validationError(instance)
}

// validatePluginDirReadSet is validatePluginDir plus the (path, stat) identity
// of every path the load consulted. The read set is returned even when
// validation fails: a broken plugin's answer is what the gate caches, so its
// recorded read set must move when the files that answer came from change.
func validatePluginDirReadSet(dir string) ([]ReadStamp, error) {
	instance, reads, err := agentplugin.LoadWithReadSet(dir)
	if err != nil {
		return reads, err
	}
	return reads, validationError(instance)
}

func validationError(instance agentplugin.Instance) error {
	if len(instance.SkippedComponents) > 0 {
		skipped := instance.SkippedComponents[0]
		return fmt.Errorf("%s file %q: %s", skipped.Kind, filepath.Base(skipped.File), skipped.Reason)
	}
	return nil
}

// pluginManifestVersion returns the plugin.json "version" (best effort; "" on
// any error or absence), for computeVersion.
func pluginManifestVersion(dir string) string {
	for _, mf := range []string{".claude-plugin", ".codex-plugin"} {
		data, err := readMetadataFile(filepath.Join(dir, mf, "plugin.json"))
		if err != nil {
			continue
		}
		var m struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(data, &m) == nil {
			return m.Version
		}
	}
	return ""
}
