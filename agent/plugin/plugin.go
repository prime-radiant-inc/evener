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
		return errors.New("plugin name must not be empty")
	}
	if !kebabCaseRe.MatchString(name) {
		return fmt.Errorf("plugin name %q must be kebab-case (lowercase alphanumeric with hyphens, no leading/trailing hyphens)", name)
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

	// UnsupportedHooks is the set of Claude-recognized events declared by this
	// plugin that evener does not currently fire (tier: reserved-placeholder).
	// Populated by Load; empty when no such events are declared.
	UnsupportedHooks map[HookEvent]bool
	// UnknownHooks is the set of event names declared by this plugin that evener
	// does not recognize as Claude events at all.
	UnknownHooks map[string]bool
}

// discoverPluginSkills scans a plugin's skills directories and returns
// skills namespaced as "pluginName:skillName".
func discoverPluginSkills(pluginDir, pluginName string) map[string]skill.SkillMeta {
	dirs := resolveComponentDirs(pluginDir, "skills", nil)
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
	return discoverPluginMCPConfigsWith(pluginDir, manifestMCPServers, pluginName, mcpconfig.ParseServerMapUntrusted, mcpconfig.StrictDiscovery, "")
}

// discoverPluginMCPConfigsWithLaunchEnvMode resolves a plugin's MCP configs
// under a launch overlay and a discovery mode. Plugin
// expansion stays limited to launchEnv, and the mode only relaxes what the
// caller is resolving for (logout omits unavailable sign-in fields and leaves
// unrelated fields unevaluated; endpoints remain strict).
func discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir string, manifestMCPServers json.RawMessage, pluginName string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode) ([]mcpconfig.ServerConfig, []string, error) {
	return discoverPluginMCPConfigsWithLaunchEnvModeForTarget(pluginDir, manifestMCPServers, pluginName, launchEnv, mode, "")
}

// discoverPluginMCPConfigsWithLaunchEnvModeForTarget is
// discoverPluginMCPConfigsWithLaunchEnvMode for a named logout target: when
// the manifest's inline layer declares targetServer, a malformed lower
// .mcp.json layer cannot determine the target's endpoint and is skipped.
func discoverPluginMCPConfigsWithLaunchEnvModeForTarget(pluginDir string, manifestMCPServers json.RawMessage, pluginName string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode, targetServer string) ([]mcpconfig.ServerConfig, []string, error) {
	parse := func(servers map[string]json.RawMessage, source string) ([]mcpconfig.ServerConfig, error) {
		return mcpconfig.ParseServerMapUntrustedWithLaunchEnvMode(servers, source, launchEnv, mode)
	}
	return discoverPluginMCPConfigsWith(pluginDir, manifestMCPServers, pluginName, parse, mode, targetServer)
}

func discoverPluginMCPConfigsWith(pluginDir string, manifestMCPServers json.RawMessage, pluginName string, parse func(map[string]json.RawMessage, string) ([]mcpconfig.ServerConfig, error), mode mcpconfig.DiscoveryMode, targetServer string) ([]mcpconfig.ServerConfig, []string, error) {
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
			// A named logout may ignore this error if the manifest supplies
			// the requested server; decide after reading the higher-precedence
			// inline layer.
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

	if lowerErr != nil && !inlineSuppliesLogoutTarget(pluginName, inlineConfigs, targetServer) {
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

// inlineSuppliesLogoutTarget reports whether the plugin manifest's inline
// layer declares the namespaced server being logged out.
func inlineSuppliesLogoutTarget(pluginName string, inlineConfigs []mcpconfig.ServerConfig, targetServer string) bool {
	prefix := "plugin_" + pluginName + "_"
	if targetServer == "" || !strings.HasPrefix(targetServer, prefix) {
		return false
	}
	localName := strings.TrimPrefix(targetServer, prefix)
	return slices.ContainsFunc(inlineConfigs, func(cfg mcpconfig.ServerConfig) bool {
		return cfg.Name == localName
	})
}

func loadPluginMCPFileWith(path, pluginDir string, parse func(map[string]json.RawMessage, string) ([]mcpconfig.ServerConfig, error)) ([]mcpconfig.ServerConfig, error) {
	data, err := pluginReadFile(path)
	if err != nil {
		return nil, err
	}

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

// Load reads a plugin manifest from <dir>/.claude-plugin/plugin.json, falling
// back to <dir>/.codex-plugin/plugin.json only when no Claude manifest exists,
// parses it, and returns an Instance with Dir set to the resolved absolute path.
// Claude is preferred because evener preserves conversation context across resume
// (it replays the transcript), matching Claude Code's resume semantics; the
// codex flavor's SessionStart hooks re-inject on resume, which double-injects
// under evener. The chosen flavor is recorded in Instance.ManifestFlavor.
func Load(dir string) (Instance, error) {
	return loadWithMCPDiscovery(dir, pluginDiscoverMCP)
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
	})
}

// LoadWithLaunchEnvModeForTarget is LoadWithLaunchEnvMode for a named logout
// target: targetServer names the server being logged out, so a plugin whose
// manifest inline layer declares that server can skip a malformed lower
// .mcp.json layer that cannot determine the target's endpoint.
func LoadWithLaunchEnvModeForTarget(dir string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode, targetServer string) (Instance, error) {
	return loadWithMCPDiscovery(dir, func(pluginDir string, manifestMCPServers json.RawMessage, pluginName string) ([]mcpconfig.ServerConfig, []string, error) {
		return discoverPluginMCPConfigsWithLaunchEnvModeForTarget(pluginDir, manifestMCPServers, pluginName, launchEnv, mode, targetServer)
	})
}

func loadWithMCPDiscovery(dir string, discoverMCP func(string, json.RawMessage, string) ([]mcpconfig.ServerConfig, []string, error)) (Instance, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Instance{}, fmt.Errorf("resolving plugin dir %q: %w", dir, err)
	}
	resolved, err = pluginAbs(resolved)
	if err != nil {
		return Instance{}, fmt.Errorf("resolving plugin dir %q: %w", dir, err)
	}

	manifestPath := filepath.Join(resolved, ".claude-plugin", "plugin.json")
	flavor := "claude"
	if _, err := pluginStat(manifestPath); err != nil {
		if !os.IsNotExist(err) {
			return Instance{}, fmt.Errorf("reading plugin manifest %q: %w", manifestPath, err)
		}
		manifestPath = filepath.Join(resolved, ".codex-plugin", "plugin.json")
		flavor = "codex"
	}
	data, err := pluginReadFile(manifestPath)
	if err != nil {
		return Instance{}, fmt.Errorf("reading plugin manifest %q: %w", manifestPath, err)
	}

	manifest, err := ParseManifest(data)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}

	lp := Instance{Manifest: manifest, Dir: resolved, ManifestFlavor: flavor, ManifestPath: manifestPath}
	lp.Skills = discoverPluginSkills(resolved, manifest.Name)

	agents, skippedAgents, err := pluginDiscoverAgents(resolved, manifest.Agents, manifest.Name)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	lp.Agents = agents

	commands, skippedCommands, err := pluginDiscoverCommands(resolved, manifest.Commands, manifest.Name)
	if err != nil {
		return Instance{}, fmt.Errorf("in plugin at %q: %w", resolved, err)
	}
	lp.Commands = commands
	lp.SkippedComponents = slices.Concat(skippedAgents, skippedCommands)

	hooks, unsupportedHooks, unknownHooks, err := pluginDiscoverHooks(resolved, manifest.Hooks, manifest.Name)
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
	// Cause is the load error for a broken plugin directory, when one exists:
	// callers that must not fail soft on a logout configuration decode error
	// inspect it.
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

// LoadAllFailSoftWithLaunchEnvModeForTarget is LoadAllFailSoftWithLaunchEnvMode
// with a named logout target for the same manifest-over-lower-layer rule as
// LoadWithLaunchEnvModeForTarget.
func LoadAllFailSoftWithLaunchEnvModeForTarget(dirs []string, launchEnv map[string]string, mode mcpconfig.DiscoveryMode, targetServer string) ([]Instance, []SkippedPlugin) {
	return loadAllFailSoft(dirs, func(dir string) (Instance, error) {
		return LoadWithLaunchEnvModeForTarget(dir, launchEnv, mode, targetServer)
	})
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
func resolveComponentDirs(pluginDir string, defaultName string, override any) []string {
	var dirs []string

	// Include the default dir if it exists on disk.
	defaultDir := filepath.Join(pluginDir, defaultName)
	if info, err := pluginStat(defaultDir); err == nil && info.IsDir() {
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
func componentMarkdownFiles(paths []string) ([]string, error) {
	var files []string
	for _, p := range paths {
		absolute, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("resolving component path %q: %w", p, err)
		}
		p = absolute
		info, err := pluginStat(p)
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
		entries, err := pluginReadDir(p)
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
