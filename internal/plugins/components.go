package plugins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	agentplugin "primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/internal/bundled"
)

// PluginHookEvent counts the hooks one plugin declares for one hook event
// name.
type PluginHookEvent struct {
	Event string `json:"event"`
	Count int    `json:"count"`
}

// PluginComponents is one plugin's loaded component inventory: the bare names
// of its skills, agents, commands, and MCP servers, one row per hook event
// name it declares, and any load warnings. Empty (every slice nil) is a
// loadable plugin with zero components.
type PluginComponents struct {
	Skills     []string          `json:"skills,omitempty"`
	Agents     []string          `json:"agents,omitempty"`
	Commands   []string          `json:"commands,omitempty"`
	Hooks      []PluginHookEvent `json:"hooks,omitempty"`
	MCPServers []string          `json:"mcpServers,omitempty"`
	Warnings   []string          `json:"warnings,omitempty"`
}

// DescribeComponents maps one loaded plugin Instance to its component
// inventory. The loader namespaces every name it discovers —
// "plugin-name:" before skills, agents and commands, "plugin_<plugin-name>_"
// before MCP servers — and the inventory carries bare names, so each is
// stripped back to what the plugin itself declared. Every list is sorted, so
// two descriptions of the same plugin read the same.
func DescribeComponents(instance agentplugin.Instance) PluginComponents {
	return PluginComponents{
		Skills:     barePluginNames(instance.Skills),
		Agents:     barePluginNames(instance.Agents),
		Commands:   barePluginNames(instance.Commands),
		Hooks:      pluginHookEvents(instance.Hooks),
		MCPServers: barePluginMCPServerNames(instance),
		Warnings:   pluginLoadWarnings(instance),
	}
}

// barePluginNames strips the loader's "plugin-name:" namespace from each key
// and returns the bare names sorted. The manifest name is validated non-empty
// kebab-case, so a key's first ":" is the namespace separator; a key without
// one (impossible from the loader) keeps its whole text.
func barePluginNames[V any](namespaced map[string]V) []string {
	if len(namespaced) == 0 {
		return nil
	}
	names := make([]string, 0, len(namespaced))
	for _, key := range slices.Sorted(maps.Keys(namespaced)) {
		if _, bare, ok := strings.Cut(key, ":"); ok {
			names = append(names, bare)
		} else {
			names = append(names, key)
		}
	}
	return names
}

// barePluginMCPServerNames strips the loader's "plugin_<plugin-name>_"
// namespace from each server config's name and returns the bare server names
// sorted.
func barePluginMCPServerNames(instance agentplugin.Instance) []string {
	if len(instance.MCPConfigs) == 0 {
		return nil
	}
	prefix := "plugin_" + instance.Manifest.Name + "_"
	names := make([]string, 0, len(instance.MCPConfigs))
	for _, server := range instance.MCPConfigs {
		names = append(names, strings.TrimPrefix(server.Name, prefix))
	}
	slices.Sort(names)
	return names
}

// pluginHookEvents reduces the loader's per-event hook lists to one count row
// per declared event, sorted by event name.
func pluginHookEvents(hooks map[agentplugin.HookEvent][]agentplugin.RegisteredHook) []PluginHookEvent {
	if len(hooks) == 0 {
		return nil
	}
	events := make([]PluginHookEvent, 0, len(hooks))
	for _, event := range slices.Sorted(maps.Keys(hooks)) {
		events = append(events, PluginHookEvent{Event: string(event), Count: len(hooks[event])})
	}
	return events
}

// pluginLoadWarnings concatenates the diagnostics a plugin load itself
// produced: the loader's MCP config warnings as-is, one row per skipped
// component file (kind and file the loader recorded, then its own reason),
// and one note per declared hook event evener will never fire. Reserved
// events (recognized Claude events evener does not fire) and unrecognized
// event names take their sentences from the plugin package, which the
// session-load warnings use too, so a plugin's diagnostics read the same
// wherever they surface.
func pluginLoadWarnings(instance agentplugin.Instance) []string {
	var warnings []string
	warnings = append(warnings, instance.MCPConfigWarnings...)
	for _, skipped := range instance.SkippedComponents {
		warnings = append(warnings, fmt.Sprintf("%s %s skipped: %s", skipped.Kind, filepath.Base(skipped.File), skipped.Reason))
	}
	for _, event := range slices.Sorted(maps.Keys(instance.UnsupportedHooks)) {
		warnings = append(warnings, agentplugin.UnsupportedHookEventWarning(instance.Manifest.Name, string(event)))
	}
	for _, event := range slices.Sorted(maps.Keys(instance.UnknownHooks)) {
		warnings = append(warnings, agentplugin.UnknownHookEventWarning(instance.Manifest.Name, event))
	}
	return warnings
}

// InspectTarget names one plugin to load for display: an installed
// plugin/marketplace pair, or a directory path — exactly one of the two.
type InspectTarget struct {
	Plugin      string
	Marketplace string
	Path        string
}

// Inspect loads the one plugin target names — the registry entry's
// InstallPath for an installed pair, target.Path otherwise — and returns
// plugin.Load's result. An unpublished bundled preview path is loaded through
// private staging without publication. It performs no fail-soft: mapping any
// error to a display-level error is the hub handler's job.
func (m *Manager) Inspect(ctx context.Context, target InspectTarget) (agentplugin.Instance, error) {
	if target.Path != "" {
		if name := m.unpublishedBundledName(target.Path); name != "" {
			return m.inspectBundledPreview(ctx, name)
		}
		return pluginLoad(target.Path)
	}
	if _, err := m.loadMigratedMarketplaces(ctx, installAcquireLock); err != nil {
		return agentplugin.Instance{}, err
	}
	registry, err := m.loadRegistry()
	if err != nil {
		return agentplugin.Instance{}, err
	}
	key := registryKey(target.Plugin, target.Marketplace)
	if entries := registry.Plugins[key]; len(entries) > 0 {
		return pluginLoad(entries[0].InstallPath)
	}
	return agentplugin.Instance{}, fmt.Errorf("%s: %w", key, ErrNotInstalled)
}

// Only a missing current build's content-addressed bundled destination can
// name an unpublished preview. Existing broken directories, installed cache
// paths and missing revisions from other builds must keep their load errors.
func (m *Manager) unpublishedBundledName(path string) string {
	store, err := m.storePath(bundledDirName)
	if err != nil || filepath.Dir(filepath.Clean(path)) != store {
		return ""
	}
	name, digest, ok := splitBundledDigestName(filepath.Base(path))
	if !ok {
		return ""
	}
	current, err := bundledPluginDigest(name)
	if err != nil || current != digest {
		return ""
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return name
}

func (m *Manager) inspectBundledPreview(ctx context.Context, name string) (instance agentplugin.Instance, err error) {
	dest, staging, _, err := m.prepareBundledStore(ctx, name, previewBundledStore)
	if err != nil {
		return agentplugin.Instance{}, err
	}
	if staging == nil {
		return pluginLoad(dest)
	}
	defer staging.release()
	defer func() { err = errors.Join(err, removeBundledPreview(staging.dir)) }()
	if err := copyBundledPayload(staging.payload, mustSubFS(bundled.Plugins(), name)); err != nil {
		return agentplugin.Instance{}, fmt.Errorf("stage bundled plugin %s for inspection: %w", name, err)
	}
	return pluginLoad(staging.payload)
}
