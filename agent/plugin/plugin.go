// Package plugin loads Claude Code-style plugins from disk — their manifest,
// skills, subagents, hooks, and MCP server configs — into typed values the
// agent engine consumes. It also parses per-project plugin settings.
package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/skill"
)

var (
	pluginAbs = filepath.Abs
	// pluginReadFile is the single whole-file read the loaders in this package
	// go through (manifests, hooks files, .mcp.json, plugin and evener-wide
	// component files). It must refuse a FIFO or device instead of parking the
	// load on it.
	pluginReadFile         = execenv.ReadFileCapped
	pluginReadDir          = os.ReadDir
	pluginStat             = os.Stat
	pluginDiscoverAgents   = discoverPluginAgents
	pluginDiscoverCommands = discoverPluginCommands
	pluginDiscoverHooks    = discoverPluginHooksDiag
	pluginDiscoverMCP      = discoverPluginMCPConfigs
)

// ErrLogoutMCPConfig marks a plugin MCP config layer that could not be decoded
// during logout discovery. Named logout refuses deletion rather than skipping
// the layer and resolving a lower-precedence declaration.
var ErrLogoutMCPConfig = errors.New("plugin MCP config could not be decoded during logout discovery")

// SkippedComponent names a command or agent file a plugin load skipped and why.
type SkippedComponent struct {
	Kind   string // "command" or "agent"
	File   string // absolute path of the skipped file
	Reason string
}

// Manifest represents a parsed plugin.json file.
// Fields like Author, Commands, Agents, Hooks, and MCPServers use
// json.RawMessage because their shapes vary (string, array, or object).
type Manifest struct {
	Name        string          `json:"name"`
	Version     string          `json:"version,omitempty"`
	Description string          `json:"description,omitempty"`
	Author      json.RawMessage `json:"author,omitempty"`
	Homepage    string          `json:"homepage,omitempty"`
	Repository  string          `json:"repository,omitempty"`
	License     string          `json:"license,omitempty"`
	Keywords    []string        `json:"keywords,omitempty"`
	Commands    json.RawMessage `json:"commands,omitempty"`
	Agents      json.RawMessage `json:"agents,omitempty"`
	Hooks       json.RawMessage `json:"hooks,omitempty"`
	MCPServers  json.RawMessage `json:"mcpServers,omitempty"` //nolint:tagliatelle // upstream .mcp.json key spelling
}

// kebabCaseRe matches valid kebab-case names: lowercase alphanumeric,
// optionally separated by single hyphens, no leading/trailing hyphens.
var kebabCaseRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// validatePluginName checks that name is non-empty kebab-case
// (lowercase alphanumeric with hyphens, no leading/trailing hyphens).
func validatePluginName(name string) error {
	if name == "" {
		return fmt.Errorf("%w must not be empty", ErrInvalidPluginName)
	}
	if !kebabCaseRe.MatchString(name) {
		return fmt.Errorf("%w %q must be kebab-case (lowercase alphanumeric with hyphens, no leading/trailing hyphens)", ErrInvalidPluginName, name)
	}
	return nil
}

// ParseManifest unmarshals JSON plugin manifest data and validates
// the required name field.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parsing plugin manifest: %w", err)
	}
	if err := validatePluginName(m.Name); err != nil {
		return Manifest{}, fmt.Errorf("invalid plugin manifest: %w", err)
	}
	return m, nil
}

// expandPluginRoot replaces plugin-root placeholders with pluginDir in s.
func expandPluginRoot(s string, pluginDir string) string {
	s = strings.ReplaceAll(s, "${CLAUDE_PLUGIN_ROOT}", pluginDir)
	return strings.ReplaceAll(s, "${PLUGIN_ROOT}", pluginDir)
}

// expandPluginRootExpr is expandPluginRoot for text the shared
// $-expression parser reads afterwards (the MCP config surfaces): a plugin
// directory whose own path carries a $ would otherwise become expression
// material, so the substituted path's dollars are escaped and the parser
// emits them as literal text. The hook surfaces run the substituted text
// through a shell, not the parser, and keep expandPluginRoot.
func expandPluginRootExpr(s string, pluginDir string) string {
	return expandPluginRoot(s, strings.ReplaceAll(pluginDir, "$", "$$"))
}

// Instance represents a plugin that has been loaded from disk.
type Instance struct {
	Manifest Manifest // parsed plugin.json
	Dir      string   // absolute path = CLAUDE_PLUGIN_ROOT
	// ManifestFlavor is which manifest directory the plugin was loaded from:
	// "claude" for .claude-plugin, "codex" for .codex-plugin. A plugin that
	// ships both flavors loads the Claude one (see Load); the flavor is surfaced
	// at load time so a wrong-flavor load (e.g. codex hooks that re-inject on
	// resume) is diagnosable.
	ManifestFlavor string
	// ManifestPath is the absolute path of the plugin.json that was loaded.
	ManifestPath string
	Skills       map[string]skill.SkillMeta     // namespaced as "plugin-name:skill-name"
	Agents       map[string]Agent               // namespaced as "plugin-name:agent-name"
	Commands     map[string]Command             // namespaced as "plugin-name:command-name"
	Hooks        map[HookEvent][]RegisteredHook // keyed by event type
	MCPConfigs   []mcpconfig.ServerConfig       // namespaced as "plugin_<name>_<server>"
	// MCPConfigWarnings names non-fatal MCP config problems discovered while
	// loading this plugin (an unreadable/malformed .mcp.json file, malformed
	// inline mcpServers JSON, or an inline entry that fails validation): the
	// affected layer is skipped, but the plugin's skills/agents/hooks still load.
	MCPConfigWarnings []string
	// SkippedComponents lists the command and agent files that could not be
	// read or parsed. Each costs only itself: the plugin's other commands,
	// agents, skills, hooks and MCP servers still load.
	SkippedComponents []SkippedComponent

	// selectionMCP caches the raw .mcp.json bytes captured by LoadForSelection
	// so ResolveLogoutServer can decode them after a staged bundled directory
	// is removed.
	selectionMCP selectionMCPFile

	// UnsupportedHooks is the set of Claude-recognized events declared by this
	// plugin that evener does not currently fire (tier: reserved-placeholder).
	// Populated by Load; empty when no such events are declared.
	UnsupportedHooks map[HookEvent]bool
	// UnknownHooks is the set of event names declared by this plugin that evener
	// does not recognize as Claude events at all.
	UnknownHooks map[string]bool
}

type selectionMCPFile struct {
	read    bool
	present bool
	data    []byte
	err     error
}

// discoverPluginSkills scans a plugin's skills directories and returns
// skills namespaced as "pluginName:skillName".
func discoverPluginSkills(pluginDir, pluginName string) map[string]skill.SkillMeta {
	dirs := resolveComponentDirs(pluginDir, "skills", nil, nil)
	raw := map[string]skill.SkillMeta{}
	for _, dir := range dirs {
		skill.ScanSkillsDir(dir, raw)
	}
	namespaced := make(map[string]skill.SkillMeta, len(raw))
	for name, meta := range raw {
		namespaced[pluginName+":"+name] = meta
	}
	return namespaced
}

// discoverPluginMCPConfigs reads MCP server configs from a plugin's .mcp.json
// file and/or inline manifest mcpServers field. Server names are prefixed with
// "plugin_<pluginName>_" and ${CLAUDE_PLUGIN_ROOT} is expanded to pluginDir.
// Both layers parse untrusted — plugin content is third-party, and expansion
// runs commands on the host — so a $(command) expression is refused at load
// like any other config-parse failure.
//
// Config-layer problems — an unreadable/malformed .mcp.json file, malformed
// inline mcpServers JSON, or an inline entry that fails ParseServerMap
// validation (empty name, unset ${VAR}) — degrade to an entry in the returned
// warnings slice instead of aborting the plugin load; the affected layer is
// simply skipped. The error return is reserved for failures none of these
// config-parse paths produce.
func discoverPluginMCPConfigs(pluginDir string, manifestMCPServers json.RawMessage, pluginName string) ([]mcpconfig.ServerConfig, []string, error) {
	return discoverPluginMCPConfigsWith(pluginDir, manifestMCPServers, pluginName, mcpconfig.ParseServerMapUntrusted, mcpconfig.StrictDiscovery)
}

// discoverPluginMCPConfigsWithLaunchEnvMode resolves a plugin's MCP configs
// under a launch overlay and a discovery mode. Plugin
// expansion stays limited to launchEnv, and the mode only relaxes what the
// caller is resolving for (logout omits unavailable sign-in fields and leaves
// unrelated fields unevaluated; endpoints remain strict).
func discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir string, manifestMCPServers json.RawMessage, pluginName string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode) ([]mcpconfig.ServerConfig, []string, error) {
	parse := func(servers map[string]json.RawMessage, source string) ([]mcpconfig.ServerConfig, error) {
		return mcpconfig.ParseServerMapUntrustedWithLaunchEnvMode(servers, source, launchEnv, mode)
	}
	return discoverPluginMCPConfigsWith(pluginDir, manifestMCPServers, pluginName, parse, mode)
}

func discoverPluginMCPConfigsWith(pluginDir string, manifestMCPServers json.RawMessage, pluginName string, parse func(map[string]json.RawMessage, string) ([]mcpconfig.ServerConfig, error), mode mcpconfig.DiscoveryMode) ([]mcpconfig.ServerConfig, []string, error) {
	var layers [][]mcpconfig.ServerConfig
	var warnings []string
	logoutError := func(err error) error {
		return fmt.Errorf("%w: plugin %q: MCP config failed: %w", ErrLogoutMCPConfig, pluginName, err)
	}

	// Layer 1: .mcp.json file in the plugin directory.
	mcpPath := filepath.Join(pluginDir, ".mcp.json")
	var lowerErr error
	fileConfigs, err := loadPluginMCPFileWith(mcpPath, pluginDir, parse)
	switch {
	case err == nil:
		layers = append(layers, fileConfigs)
	case os.IsNotExist(err):
		// Missing file is not an error.
	default:
		if mode == mcpconfig.LogoutDiscovery {
			// Generic logout discovery cannot determine whether the inline
			// layer shadows this malformed lower layer.
			lowerErr = err
		} else {
			warnings = append(warnings, fmt.Sprintf("plugin %q: MCP config failed: %v", pluginName, err))
		}
	}

	// Layer 2: Inline mcpServers from the manifest.
	var inlineConfigs []mcpconfig.ServerConfig
	if len(manifestMCPServers) > 0 {
		expanded := expandPluginRootExpr(string(manifestMCPServers), pluginDir)
		var servers map[string]json.RawMessage
		if err := json.Unmarshal([]byte(expanded), &servers); err != nil {
			if mode == mcpconfig.LogoutDiscovery {
				return nil, nil, logoutError(err)
			}
			warnings = append(warnings, fmt.Sprintf("plugin %q: MCP config failed: %v", pluginName, err))
		} else if len(servers) > 0 {
			inlineConfigs, err = parse(servers, "inline")
			if err != nil {
				if mode == mcpconfig.LogoutDiscovery {
					return nil, nil, logoutError(err)
				}
				warnings = append(warnings, fmt.Sprintf("plugin %q: MCP config failed: %v", pluginName, err))
			} else {
				layers = append(layers, inlineConfigs)
			}
		}
	}

	if lowerErr != nil {
		return nil, nil, logoutError(lowerErr)
	}

	merged := mcpconfig.Merge(layers...)
	if len(merged) == 0 {
		return nil, warnings, nil
	}

	// Namespace server names.
	prefix := "plugin_" + pluginName + "_"
	for i := range merged {
		merged[i].Name = prefix + merged[i].Name
	}
	return merged, warnings, nil
}

// ResolveLogoutServer resolves one local server name from a selected plugin
// instance's MCP layers, searching the inline manifest mcpServers layer
// before .mcp.json. It returns the declaration namespaced as
// plugin_<name>_<server>. A malformed layer that could declare the server
// returns ErrLogoutMCPConfig, and layers below a declaration are not read.
func ResolveLogoutServer(instance Instance, launchEnv map[string]string, serverName string) (mcpconfig.ServerConfig, bool, error) {
	pluginName := instance.Manifest.Name
	prefix := "plugin_" + pluginName + "_"
	parse := func(servers map[string]json.RawMessage, source string) ([]mcpconfig.ServerConfig, error) {
		return mcpconfig.ParseServerMapUntrustedWithLaunchEnvMode(servers, source, launchEnv, mcpconfig.LogoutDiscovery)
	}
	logoutError := func(err error) error {
		return fmt.Errorf("%w: plugin %q: MCP config failed: %w", ErrLogoutMCPConfig, pluginName, err)
	}
	find := func(configs []mcpconfig.ServerConfig) (mcpconfig.ServerConfig, bool) {
		for _, cfg := range configs {
			if cfg.Name == serverName {
				cfg.Name = prefix + serverName
				return cfg, true
			}
		}
		return mcpconfig.ServerConfig{}, false
	}

	if len(instance.Manifest.MCPServers) > 0 {
		expanded := expandPluginRootExpr(string(instance.Manifest.MCPServers), instance.Dir)
		var servers map[string]json.RawMessage
		if err := json.Unmarshal([]byte(expanded), &servers); err != nil {
			return mcpconfig.ServerConfig{}, false, logoutError(err)
		}
		if len(servers) > 0 {
			configs, err := parse(servers, "inline")
			if err != nil {
				return mcpconfig.ServerConfig{}, false, logoutError(err)
			}
			if cfg, ok := find(configs); ok {
				return cfg, true, nil
			}
		}
	}

	mcpPath := filepath.Join(instance.Dir, ".mcp.json")
	data, present, err := pluginMCPFileBytes(instance, mcpPath)
	if err != nil || !present {
		if err != nil {
			return mcpconfig.ServerConfig{}, false, logoutError(err)
		}
		return mcpconfig.ServerConfig{}, false, nil
	}
	configs, err := parsePluginMCPFile(data, mcpPath, instance.Dir, parse)
	if err != nil {
		return mcpconfig.ServerConfig{}, false, logoutError(err)
	}
	if cfg, ok := find(configs); ok {
		return cfg, true, nil
	}
	return mcpconfig.ServerConfig{}, false, nil
}

func pluginMCPFileBytes(instance Instance, path string) ([]byte, bool, error) {
	if instance.selectionMCP.read {
		return instance.selectionMCP.data, instance.selectionMCP.present, instance.selectionMCP.err
	}
	data, err := pluginReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func parsePluginMCPFile(data []byte, path, pluginDir string, parse func(map[string]json.RawMessage, string) ([]mcpconfig.ServerConfig, error)) ([]mcpconfig.ServerConfig, error) {
	// Expand ${CLAUDE_PLUGIN_ROOT} before env-var expansion so
	// expandEnvVars (called by serverJSONToConfig) doesn't fail on it,
	// with the substituted path's dollars escaped so a plugin directory
	// containing a $ reads as literal text, not expression material.
	expanded := expandPluginRootExpr(string(data), pluginDir)

	var cf struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"` //nolint:tagliatelle // upstream .mcp.json key spelling
	}
	if err := json.Unmarshal([]byte(expanded), &cf); err != nil {
		return nil, fmt.Errorf("parsing MCP config %s: %w", path, err)
	}

	return parse(cf.MCPServers, path)
}

func loadPluginMCPFileWith(path, pluginDir string, parse func(map[string]json.RawMessage, string) ([]mcpconfig.ServerConfig, error)) ([]mcpconfig.ServerConfig, error) {
	data, err := pluginReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePluginMCPFile(data, path, pluginDir, parse)
}

// Load reads a plugin manifest from <dir>/.claude-plugin/plugin.json, falling
// back to <dir>/.codex-plugin/plugin.json only when no Claude manifest exists,
// parses it, and returns an Instance with Dir set to the resolved absolute path.
// Claude is preferred because evener preserves conversation context across resume
// (it replays the transcript), matching Claude Code's resume semantics; the
// codex flavor's SessionStart hooks re-inject on resume, which double-injects
// under evener. The chosen flavor is recorded in Instance.ManifestFlavor.
func Load(dir string) (Instance, error) {
	return loadWithMCPDiscovery(dir, pluginDiscoverMCP, nil)
}

// LoadWithReadSet is Load plus the (path, stat) identity of every manifest,
// agent, command, and hook input whose state can change Broken, including
// paths outside the plugin directory that overrides or symlinks resolve to
// and the class of any failed stat. The read set is returned even when the
// load fails, so validation of a broken plugin records what it read before
// the failure too.
func LoadWithReadSet(dir string) (Instance, []ReadStamp, error) {
	rec := &readRecorder{}
	instance, err := loadWithMCPDiscovery(dir, pluginDiscoverMCP, rec)
	return instance, rec.stamps(), err
}

// LoadWithLaunchEnv is Load with MCP server configs expanded under launchEnv
// instead of the process environment: launchEnv answers every ${VAR}
// reference and the process environment answers none, so a launch-only
// resolution never reads ambient credentials. The .mcp.json file layer and
// inline manifest mcpServers layer still expand ${CLAUDE_PLUGIN_ROOT} and
// namespace their server names with plugin_<name>_.
func LoadWithLaunchEnv(dir string, launchEnv map[string]string) (Instance, error) {
	return LoadWithLaunchEnvMode(dir, launchEnv, mcpconfig.StrictDiscovery)
}

// LoadWithLaunchEnvMode is LoadWithLaunchEnv under a discovery mode for plugin
// MCP configs.
func LoadWithLaunchEnvMode(dir string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode) (Instance, error) {
	return loadWithMCPDiscovery(dir, func(pluginDir string, manifestMCPServers json.RawMessage, pluginName string) ([]mcpconfig.ServerConfig, []string, error) {
		return discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, manifestMCPServers, pluginName, launchEnv, mode)
	}, nil)
}

// LoadForSelection loads a plugin manifest and components without decoding
// its MCP layers, so existing plugin selection can identify the winning
// candidate before selected candidates' MCP configs are resolved. It captures
// .mcp.json while dir is live so ResolveLogoutServer can decode it after a
// staged bundled directory is removed.
func LoadForSelection(dir string) (Instance, error) {
	var captured selectionMCPFile
	instance, err := loadWithMCPDiscovery(dir, func(pluginDir string, _ json.RawMessage, _ string) ([]mcpconfig.ServerConfig, []string, error) {
		captured.read = true
		data, readErr := pluginReadFile(filepath.Join(pluginDir, ".mcp.json"))
		switch {
		case readErr == nil:
			captured.present = true
			captured.data = data
		case !os.IsNotExist(readErr):
			captured.err = readErr
		}
		return nil, nil, nil
	}, nil)
	if err != nil {
		return Instance{}, err
	}
	instance.selectionMCP = captured
	return instance, nil
}

func loadWithMCPDiscovery(dir string, discoverMCP func(string, json.RawMessage, string) ([]mcpconfig.ServerConfig, []string, error), rec *readRecorder) (Instance, error) {
	rec.record(dir)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Instance{}, fmt.Errorf("resolving plugin dir %q: %w", dir, err)
	}
	resolved, err = pluginAbs(resolved)
	if err != nil {
		return Instance{}, fmt.Errorf("resolving plugin dir %q: %w", dir, err)
	}
	if resolved != dir {
		rec.record(resolved)
	}

	manifestPath := filepath.Join(resolved, ".claude-plugin", "plugin.json")
	flavor := "claude"
	if _, err := rec.stat(manifestPath); err != nil {
		if !os.IsNotExist(err) {
			return Instance{}, fmt.Errorf("reading plugin manifest %q: %w", manifestPath, err)
		}
		manifestPath = filepath.Join(resolved, ".codex-plugin", "plugin.json")
		flavor = "codex"
	}
	data, err := rec.readFile(manifestPath)
	if err != nil {
		return Instance{}, fmt.Errorf("reading plugin manifest %q: %w", manifestPath, err)
	}

	manifest, err := ParseManifest(data)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}

	lp := Instance{Manifest: manifest, Dir: resolved, ManifestFlavor: flavor, ManifestPath: manifestPath}
	lp.Skills = discoverPluginSkills(resolved, manifest.Name)

	agents, skippedAgents, err := pluginDiscoverAgents(resolved, manifest.Agents, manifest.Name, rec)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	lp.Agents = agents

	commands, skippedCommands, err := pluginDiscoverCommands(resolved, manifest.Commands, manifest.Name, rec)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	lp.Commands = commands
	lp.SkippedComponents = slices.Concat(skippedAgents, skippedCommands)

	hooks, unsupportedHooks, unknownHooks, err := pluginDiscoverHooks(resolved, manifest.Hooks, manifest.Name, rec)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	lp.Hooks = hooks
	lp.UnsupportedHooks = unsupportedHooks
	lp.UnknownHooks = unknownHooks

	mcpConfigs, mcpWarnings, err := discoverMCP(resolved, manifest.MCPServers, manifest.Name)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	lp.MCPConfigs = mcpConfigs
	lp.MCPConfigWarnings = mcpWarnings

	return lp, nil
}

// ManifestName resolves and validates only a plugin manifest. Batch callers
// use it to apply the same first-manifest-wins duplicate policy before any
// component loader runs, including callers that intentionally load skills
// without agents, commands, hooks, or MCP configuration.
func ManifestName(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolving plugin dir %q: %w", dir, err)
	}
	resolved, err = pluginAbs(resolved)
	if err != nil {
		return "", fmt.Errorf("resolving plugin dir %q: %w", dir, err)
	}

	manifestPath := filepath.Join(resolved, ".claude-plugin", "plugin.json")
	if _, err := pluginStat(manifestPath); err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("reading plugin manifest %q: %w", manifestPath, err)
		}
		manifestPath = filepath.Join(resolved, ".codex-plugin", "plugin.json")
	}
	data, err := pluginReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("reading plugin manifest %q: %w", manifestPath, err)
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		return "", fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	return manifest.Name, nil
}

// SkippedPlugin describes a plugin directory LoadAllFailSoft skipped instead
// of failing the whole batch, and why.
type SkippedPlugin struct {
	Dir    string // the directory that was skipped
	Name   string // the manifest name, set only when the skip was a duplicate (empty when Load itself failed)
	Reason string // human-readable reason, suitable for a user-facing warning
	// Cause is the load error for a broken plugin directory, when one exists.
	Cause error
}

// LoadAllFailSoft loads each directory in dirs independently and never aborts
// the batch: a directory that fails to load or duplicates an already-selected plugin manifest name is recorded in the
// returned skipped slice and passed over, instead of failing every other
// directory too. Duplicate selection is first-manifest-wins, even when that
// first plugin later fails an unrelated component load; this gives all batch
// callers a deterministic selection policy that skill-only readers can share.
// Use this in batch contexts — session init, the hub's command catalog —
// where one broken or duplicate directory must not brick everything else.
func LoadAllFailSoft(dirs []string) ([]Instance, []SkippedPlugin) {
	return loadAllFailSoft(dirs, Load)
}

// LoadAllFailSoftWithLaunchEnv is LoadAllFailSoft with each plugin's MCP
// server configs expanded under launchEnv instead of the process
// environment. A broken or duplicate directory is still skipped without
// failing the batch, and a plugin whose MCP layer fails still loads with its
// warnings.
func LoadAllFailSoftWithLaunchEnv(dirs []string, launchEnv map[string]string) ([]Instance, []SkippedPlugin) {
	return LoadAllFailSoftWithLaunchEnvMode(dirs, launchEnv, mcpconfig.StrictDiscovery)
}

// LoadAllFailSoftWithLaunchEnvMode is LoadAllFailSoftWithLaunchEnv under a
// discovery mode for plugin MCP configs.
func LoadAllFailSoftWithLaunchEnvMode(dirs []string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode) ([]Instance, []SkippedPlugin) {
	return loadAllFailSoft(dirs, func(dir string) (Instance, error) {
		return LoadWithLaunchEnvMode(dir, launchEnv, mode)
	})
}

// LoadAllFailSoftWithLoader is LoadAllFailSoft with each non-duplicate
// candidate loaded by load.
func LoadAllFailSoftWithLoader(dirs []string, load func(string) (Instance, error)) ([]Instance, []SkippedPlugin) {
	return loadAllFailSoft(dirs, load)
}

func loadAllFailSoft(dirs []string, load func(string) (Instance, error)) ([]Instance, []SkippedPlugin) {
	plugins := make([]Instance, 0, len(dirs))
	seen := make(map[string]string) // plugin name -> dir already loaded
	var skipped []SkippedPlugin

	for _, dir := range dirs {
		manifestName, err := ManifestName(dir)
		if err != nil {
			skipped = append(skipped, SkippedPlugin{
				Dir:    dir,
				Reason: fmt.Sprintf("skipping broken plugin at %q: %v", dir, err),
				Cause:  err,
			})
			continue
		}
		if prevDir, ok := seen[manifestName]; ok {
			skipped = append(skipped, SkippedPlugin{
				Dir:    dir,
				Name:   manifestName,
				Reason: fmt.Sprintf("skipping duplicate plugin name %q at %q (already selected from %q)", manifestName, dir, prevDir),
			})
			continue
		}
		seen[manifestName] = dir
		lp, err := load(dir)
		if err != nil {
			skipped = append(skipped, SkippedPlugin{
				Dir:    dir,
				Reason: fmt.Sprintf("skipping broken plugin at %q: %v", dir, err),
				Cause:  err,
			})
			continue
		}
		plugins = append(plugins, lp)
	}
	return plugins, skipped
}

// MergeCommands flattens plugin instances' commands (namespaced keys) and
// overlays evener-wide commands (bare keys), returning the unified command
// map a session or the hub catalog resolves against. Bare keys can never
// collide with "plugin:name" keys (evener-wide discovery rejects colons), so
// the overlay cannot shadow a plugin's qualified key; precedence between a
// bare evener-wide command and a plugin's bare-name fallback is decided by
// ResolveCommand's exact-match-first rule.
func MergeCommands(instances []Instance, evenerwide map[string]Command) map[string]Command {
	out := make(map[string]Command, len(evenerwide))
	for _, inst := range instances {
		maps.Copy(out, inst.Commands)
	}
	maps.Copy(out, evenerwide)
	return out
}

// resolveComponentDirs returns a list of absolute directory paths to scan for
// a component type. It always includes <pluginDir>/<defaultName>/ if that
// directory exists on disk. If override is a string, it is resolved relative to
// pluginDir and added. If override is a []any of strings, each is resolved and
// added. Custom paths supplement defaults, they don't replace them.
func resolveComponentDirs(pluginDir string, defaultName string, override any, rec *readRecorder) []string {
	var dirs []string

	// Include the default dir if it exists on disk.
	defaultDir := filepath.Join(pluginDir, defaultName)
	if info, err := rec.stat(defaultDir); err == nil && info.IsDir() {
		dirs = append(dirs, defaultDir)
	}

	// Resolve custom override paths relative to pluginDir.
	switch v := override.(type) {
	case string:
		dirs = append(dirs, filepath.Join(pluginDir, v))
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				dirs = append(dirs, filepath.Join(pluginDir, s))
			}
		}
	}

	return dirs
}

// componentMarkdownFiles expands resolved component paths into .md file paths.
// A path may be a directory (scanned non-recursively for .md files) or an
// individual .md file — Claude Code manifests allow both forms (e.g.
// "agents": ["./agents/browser-user.md"]). Missing paths are skipped.
func componentMarkdownFilesWithReadSet(paths []string, rec *readRecorder) ([]string, error) {
	var files []string
	for _, p := range paths {
		absolute, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("resolving component path %q: %w", p, err)
		}
		p = absolute
		info, err := rec.stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("reading component path %q: %w", p, err)
		}
		if !info.IsDir() {
			if strings.HasSuffix(p, ".md") {
				files = append(files, p)
			}
			continue
		}
		entries, err := rec.readDir(p)
		if err != nil {
			return nil, fmt.Errorf("reading component dir %q: %w", p, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			files = append(files, filepath.Join(p, entry.Name()))
		}
	}
	return files, nil
}

// ErrInvalidPluginName marks a plugin name that is empty or not kebab-case.
// Its text is the prefix its refusal wrappers add detail to.
var ErrInvalidPluginName = errors.New("plugin name")
