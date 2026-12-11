// Package acpprofile resolves operator-installed ACP harnesses on their owning host.
package acpprofile

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

type Profile struct {
	ID, Label, Command string
	Args               []string
	env                []string
	binDir             string
	mcpTools           bool
}

// MCPToolsEnabled reports whether this profile opted in to session-supplied
// MCP tool surfaces.
func (p Profile) MCPToolsEnabled() bool { return p.mcpTools }

var recipes = map[string]Profile{
	"opencode":    {Label: "OpenCode", Command: "opencode", Args: []string{"acp"}},
	"pi":          {Label: "Pi", Command: "pi-acp"},
	"antigravity": {Label: "Antigravity", Command: "agy", Args: []string{"acp"}},
	"claude":      {Label: "Claude", Command: "claude-agent-acp"},
	"codex":       {Label: "Codex", Command: "codex-acp"},
}

var profileID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Load lists installed profiles without starting any process. An uninstalled
// executable removes only its own profile from the host's catalog.
func Load(stateDir string) ([]Profile, error) {
	rows, _, err := registry(stateDir)
	if err != nil {
		return nil, err
	}
	var out []Profile
	for _, row := range rows {
		if row.registered && row.Command != "" && !row.launchBlocked {
			out = append(out, row.Profile)
		}
	}
	return out, nil
}

func manualProfiles(stateDir string) ([]Profile, map[string]bool, error) {
	if !filepath.IsAbs(stateDir) {
		return nil, nil, errors.New("ACP profile registry requires an absolute host state directory")
	}
	var config struct {
		MCP     toml.Primitive `toml:"mcp"`
		Harness []struct {
			ID, Label, Command string
			Args, Env          []string
		}
	}
	md, err := toml.DecodeFile(filepath.Join(stateDir, "acp-harnesses.toml"), &config)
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
	toolOptIns := map[string]bool{}
	if md.IsDefined("mcp") {
		var blocks map[string]toml.Primitive
		if err := md.PrimitiveDecode(config.MCP, &blocks); err == nil {
			for id, block := range blocks {
				if tools, ok := decodeMCPTools(&md, block); ok {
					toolOptIns[id] = tools
				}
			}
		}
	}
	seen := map[string]bool{}
	var out []Profile
	for _, h := range config.Harness {
		if !profileID.MatchString(h.ID) || h.ID == "evener" || h.ID == "local" || seen[h.ID] {
			return nil, nil, fmt.Errorf("invalid or duplicate ACP profile id %q", h.ID)
		}
		seen[h.ID] = true
		p := Profile{ID: h.ID, Label: h.Label, Args: h.Args, env: h.Env, mcpTools: toolOptIns[h.ID]}
		if h.Command != "" {
			if !filepath.IsAbs(h.Command) {
				return nil, nil, fmt.Errorf("ACP profile %q needs an absolute executable", h.ID)
			}
			p.Command, _ = exec.LookPath(h.Command)
		} else {
			recipe, ok := recipes[h.ID]
			if !ok || h.Args != nil {
				return nil, nil, fmt.Errorf("ACP profile %q needs an explicit executable", h.ID)
			}
			p.Args = slices.Clone(recipe.Args)
			if p.Label == "" {
				p.Label = recipe.Label
			}
			p.Command = resolveCommand(recipe.Command, absolutePathEntries(os.Getenv("PATH")))
		}
		if p.Label == "" {
			p.Label = h.ID
		}
		out = append(out, p)
	}
	return out, toolOptIns, nil
}

// decodeMCPTools decodes one [mcp.<id>] block. The allowlist is exactly
// "tools", a boolean; any other key, or a non-boolean value, fails this
// profile's policy without affecting the rest of the registry.
func decodeMCPTools(md *toml.MetaData, block toml.Primitive) (bool, bool) {
	var keys map[string]toml.Primitive
	if err := md.PrimitiveDecode(block, &keys); err != nil {
		return false, false
	}
	if len(keys) != 1 {
		return false, false
	}
	tools, ok := keys["tools"]
	if !ok {
		return false, false
	}
	var enabled bool
	if err := md.PrimitiveDecode(tools, &enabled); err != nil {
		return false, false
	}
	return enabled, true
}

func Lookup(stateDir, id string) (Profile, error) {
	ps, err := Load(stateDir)
	if err != nil {
		return Profile{}, err
	}
	for _, p := range ps {
		if p.ID == id {
			return p, nil
		}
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
			if p.binDir != "" {
				dirs = append([]string{p.binDir}, dirs...)
			}
			entry = "PATH=" + strings.Join(dirs, string(os.PathListSeparator))
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "TMPDIR":
			if !filepath.IsAbs(value) {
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
	if !hasPath && p.binDir != "" {
		out = append(out, "PATH="+p.binDir+":/usr/bin:/bin")
	}
	if p.ID == "codex" && p.binDir != "" {
		out = append(out, "CODEX_PATH="+filepath.Join(p.binDir, "codex"))
	}
	return out
}
