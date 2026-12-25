// Package acpprofile resolves operator-installed ACP harnesses on their owning host.
package acpprofile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// ACP MCP modes select whether the vendor harness owns its own prompt, tools,
// and subagents (traditional) or Evener replaces them with its native prompt,
// full tool registry over MCP, and Evener-hosted subagents (full).
const (
	MCPModeTraditional = "traditional"
	MCPModeFull        = "full"
)

type Profile struct {
	ID, Label, Command, Agent string
	Args                      []string
	env                       []string
	binDir                    string
	agentPath                 string
	// configured is the command a manual entry names, resolved or not, so the
	// row and diagnostics can report the manual command.
	configured  string
	mcpTools    bool
	mcpMode     string
	mcpChildren []string
}

// MCPToolsEnabled reports whether this profile opted in to session-supplied
// MCP tool surfaces (either traditional surface opt-in or full-tools mode).
func (p Profile) MCPToolsEnabled() bool { return p.mcpTools || p.mcpMode == MCPModeFull }

// FullToolsMode reports whether this profile replaces the vendor harness's
// built-in prompt, tools, and subagents with Evener's native tools-only host.
func (p Profile) FullToolsMode() bool { return p.mcpMode == MCPModeFull }

// MCPMode returns the effective MCP mode for this profile ("traditional" or
// "full").
func (p Profile) MCPMode() string {
	if p.mcpMode == MCPModeFull {
		return MCPModeFull
	}
	return MCPModeTraditional
}

// FullModeSupported reports whether an ACP harness with the given profile id
// or underlying agent name has a full-tools adapter.
func FullModeSupported(id, agent string) bool {
	switch {
	case id == "antigravity" || agent == "agy":
		return true
	case id == "claude" || agent == "claude":
		return true
	case id == "pi" || agent == "pi":
		return true
	default:
		return false
	}
}

// SupportsFullMode reports whether this profile has a full-tools adapter.
func (p Profile) SupportsFullMode() bool { return FullModeSupported(p.ID, p.Agent) }

// MCPChildren returns the harness ids this profile's [mcp.<id>] block names as
// child surfaces. It is the configured allowlist, not a check of what is
// installed; discovery never strips an id.
func (p Profile) MCPChildren() []string { return slices.Clone(p.mcpChildren) }

// AgentPath returns the resolved underlying agent executable path for this
// profile, or empty when no separate agent binary was resolved.
func (p Profile) AgentPath() string { return p.agentPath }

var recipes = map[string]Profile{
	"opencode":    {Label: "OpenCode", Command: "opencode", Agent: "opencode", Args: []string{"acp"}},
	"pi":          {Label: "Pi", Command: "pi-acp", Agent: "pi"},
	"antigravity": {Label: "Antigravity", Command: "agy", Agent: "agy", Args: []string{"acp"}},
	"claude":      {Label: "Claude", Command: "claude-agent-acp", Agent: "claude"},
	"codex":       {Label: "Codex", Command: "codex-acp", Agent: "codex"},
}

var profileID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// ValidID reports whether id has the shape of a harness profile id.
func ValidID(id string) bool { return profileID.MatchString(id) }

// Load lists installed profiles without starting any process. An uninstalled
// executable removes only its own profile from the host's catalog.
func Load(stateDir string) ([]Profile, error) {
	rows, _, err := registry(stateDir)
	if err != nil {
		return nil, err
	}
	var out []Profile
	for _, row := range rows {
		if row.registered && row.installed() && !row.launchBlocked {
			out = append(out, row.Profile)
		}
	}
	return out, nil
}

func manualProfiles(path string) ([]Profile, map[string]mcpPolicy, error) {
	var config struct {
		MCP     toml.Primitive `toml:"mcp"`
		Harness []struct {
			ID, Label, Command string
			Args, Env          []string
		}
	}
	md, err := toml.DecodeFile(path, &config)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	// The MCP overlay is decoded per block; its keys stay hidden behind the
	// top-level Primitive and must not fail the registry as unknown keys.
	keys := slices.DeleteFunc(md.Undecoded(), func(key toml.Key) bool {
		return len(key) > 0 && key[0] == "mcp"
	})
	if len(keys) > 0 {
		return nil, nil, fmt.Errorf("unknown ACP registry key %q", keys[0])
	}
	policies := map[string]mcpPolicy{}
	if md.IsDefined("mcp") {
		var blocks map[string]toml.Primitive
		if err := md.PrimitiveDecode(config.MCP, &blocks); err == nil {
			for id, block := range blocks {
				if policy, ok := decodeMCPBlock(&md, block); ok {
					policies[id] = policy
				}
			}
		}
	}
	seen := map[string]bool{}
	var out []Profile
	dirs := absolutePathEntries(os.Getenv("PATH"))
	for _, h := range config.Harness {
		if !ValidID(h.ID) || h.ID == "evener" || h.ID == "local" || seen[h.ID] {
			return nil, nil, fmt.Errorf("invalid or duplicate ACP profile id %q", h.ID)
		}
		seen[h.ID] = true
		policy := policies[h.ID]
		p := Profile{ID: h.ID, Label: h.Label, Args: h.Args, env: h.Env, mcpTools: policy.tools, mcpMode: policy.mode, mcpChildren: policy.children}
		if h.Command != "" {
			if !filepath.IsAbs(h.Command) {
				return nil, nil, fmt.Errorf("ACP profile %q needs an absolute executable", h.ID)
			}
			p.Command, _ = exec.LookPath(h.Command)
			p.configured = h.Command
			if recipe, ok := recipes[h.ID]; ok && !connectorRecipe(h.ID) {
				// A native recipe has no connector: the override names the agent.
				p.Agent = recipe.Agent
				p.agentPath = p.Command
			}
		} else {
			recipe, ok := recipes[h.ID]
			if !ok || h.Args != nil {
				return nil, nil, fmt.Errorf("ACP profile %q needs an explicit executable", h.ID)
			}
			p.Args = slices.Clone(recipe.Args)
			p.Agent = recipe.Agent
			if p.Label == "" {
				p.Label = recipe.Label
			}
			p.Command = resolveCommand(recipe.Command, dirs)
			p.configured = recipe.Command
			if !connectorRecipe(h.ID) {
				// A native recipe has no connector: the agent is the command.
				p.agentPath = p.Command
			} else if override := agentPathOverride(h.ID, h.Env); override != "" {
				switch {
				case filepath.IsAbs(override):
					p.agentPath, _ = exec.LookPath(override)
				case override != "." && override != ".." && !strings.ContainsRune(override, os.PathSeparator):
					p.agentPath = resolveCommand(override, dirs)
				}
			} else {
				p.agentPath = resolveCommand(recipe.Agent, dirs)
			}
		}
		if p.Label == "" {
			p.Label = h.ID
		}
		out = append(out, p)
	}
	return out, policies, nil
}

// agentPathOverride returns the connector's agent-binary override value from
// the host environment when the profile allowlists it, or "".
func agentPathOverride(id string, env []string) string {
	switch id {
	case "codex":
		if slices.Contains(env, "CODEX_PATH") {
			return os.Getenv("CODEX_PATH")
		}
	case "claude":
		if slices.Contains(env, "CLAUDE_CODE_EXECUTABLE") {
			return os.Getenv("CLAUDE_CODE_EXECUTABLE")
		}
	}
	return ""
}

// mcpPolicy is one [mcp.<id>] block's surviving keys.
type mcpPolicy struct {
	tools    bool
	mode     string
	children []string
}

// decodeMCPBlock decodes one [mcp.<id>] block. tools is a boolean opt-in, mode
// selects "traditional" or "full", and children is a string-array allowlist.
// Each known key decodes independently, so a malformed value fails only its own
// key: a bad children list leaves tools in force, a bad mode falls back to
// traditional without discarding tools or children, and a bad tools value
// leaves children. An unknown key, or a block with no keys, fails the whole
// block without affecting the rest of the registry. Decoding is syntax-only;
// installed harness ids are never consulted.
func decodeMCPBlock(md *toml.MetaData, block toml.Primitive) (mcpPolicy, bool) {
	var keys map[string]toml.Primitive
	if err := md.PrimitiveDecode(block, &keys); err != nil {
		return mcpPolicy{}, false
	}
	if len(keys) == 0 {
		return mcpPolicy{}, false
	}
	var policy mcpPolicy
	for key, primitive := range keys {
		switch key {
		case "tools":
			var enabled bool
			if err := md.PrimitiveDecode(primitive, &enabled); err == nil {
				policy.tools = enabled
			}
		case "mode":
			var mode string
			if err := md.PrimitiveDecode(primitive, &mode); err == nil && (mode == MCPModeTraditional || mode == MCPModeFull) {
				policy.mode = mode
			}
		case "children":
			var children []string
			if err := md.PrimitiveDecode(primitive, &children); err == nil {
				policy.children = children
			}
		default:
			return mcpPolicy{}, false
		}
	}
	return policy, true
}

func Lookup(stateDir, id string) (Profile, error) {
	rows, _, err := registry(stateDir)
	if err != nil {
		return Profile{}, err
	}
	for _, row := range rows {
		if row.ID != id {
			continue
		}
		if row.registered {
			if row.installed() && !row.launchBlocked {
				return row.Profile, nil
			}
			// A blocked launch still names the operator program the harness
			// needs: installing it is the one action the operator can take,
			// while the stale publication keeps the launch blocked until the
			// connector is repaired or replaced.
			if missing := row.missing(); missing != nil {
				return Profile{}, &MissingError{ID: id, Missing: *missing}
			}
		}
		break
	}
	return Profile{}, fmt.Errorf("ACP profile %q is not available on this host: %w", id, os.ErrNotExist)
}

func absolutePathEntries(path string) []string {
	return slices.DeleteFunc(filepath.SplitList(path), func(dir string) bool { return !filepath.IsAbs(dir) })
}

// Environment selects host-owned values for the vendor process. Evener's
// bearer and internal configuration stay with its AppWire owner.
func (p Profile) Environment(parent []string) []string {
	out := []string{}
	hasPath := false
	for _, entry := range parent {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || strings.HasPrefix(strings.ToUpper(key), "EVENER_") {
			continue
		}
		switch key {
		case "PATH":
			hasPath = true
			dirs := absolutePathEntries(value)
			if len(dirs) == 0 {
				dirs = []string{"/usr/bin", "/bin"}
			}
			entry = "PATH=" + strings.Join(dirs, string(os.PathListSeparator))
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "TMPDIR":
			if !filepath.IsAbs(value) {
				continue
			}
		case "USER", "LOGNAME":
			if strings.TrimSpace(value) == "" {
				continue
			}
		case "LANG", "LC_ALL":
		default:
			if !slices.Contains(p.env, key) {
				continue
			}
		}
		out = append(out, entry)
	}
	if !hasPath {
		out = append(out, "PATH=/usr/bin:/bin")
	}
	if p.ID == "codex" && p.agentPath != "" && p.binDir != "" {
		// Only the managed codex connector points at the operator's codex; a
		// manual entry keeps the environment it configured.
		out = append(out, "CODEX_PATH="+p.agentPath)
	}
	if p.ID == "claude" && p.agentPath != "" && p.binDir != "" {
		// Only the managed claude connector points at the operator's claude; a
		// manual entry keeps the environment it configured.
		out = append(out, "CLAUDE_CODE_EXECUTABLE="+p.agentPath)
	}
	if p.ID == "pi" && p.agentPath != "" && p.binDir != "" {
		// The managed pi connector runs the operator's Pi and relies on Evener
		// to grant children; a manual entry keeps its configured environment.
		out = append(out, "PI_ACP_PI_BIN="+p.agentPath, "PI_ACP_SUBAGENTS=0")
	}
	return out
}

// OwnerEnvironment selects the environment the evener serve owner of a parent
// session receives: the clean host environment filtered through the parent
// profile, extended with the declared env keys of every resolved child profile.
// A child contributes only keys it names, so a child can hand its own token to
// the parent's vendor process without granting it the whole host environment.
func OwnerEnvironment(hostEnv []string, parent Profile, children []Profile) []string {
	declared := slices.Clone(parent.env)
	for _, child := range children {
		declared = append(declared, child.env...)
	}
	owner := parent
	owner.env = declared
	owner.agentPath = ""
	return owner.Environment(hostEnv)
}

// registryFileError names path on err unless err is already a file error for
// that path, so the path appears once.
func registryFileError(path string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Path == path {
		return err
	}
	return fmt.Errorf("%s: %w", path, err)
}
