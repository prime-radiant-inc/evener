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
}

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

func manualProfiles(stateDir string) ([]Profile, error) {
	if !filepath.IsAbs(stateDir) {
		return nil, errors.New("ACP profile registry requires an absolute host state directory")
	}
	var config struct {
		Harness []struct {
			ID, Label, Command string
			Args, Env          []string
		}
	}
	md, err := toml.DecodeFile(filepath.Join(stateDir, "acp-harnesses.toml"), &config)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		return nil, fmt.Errorf("unknown ACP registry key %q", keys[0])
	}
	seen := map[string]bool{}
	var out []Profile
	for _, h := range config.Harness {
		if !profileID.MatchString(h.ID) || h.ID == "evener" || h.ID == "local" || seen[h.ID] {
			return nil, fmt.Errorf("invalid or duplicate ACP profile id %q", h.ID)
		}
		seen[h.ID] = true
		p := Profile{ID: h.ID, Label: h.Label, Args: h.Args, env: h.Env}
		if h.Command != "" {
			if !filepath.IsAbs(h.Command) {
				return nil, fmt.Errorf("ACP profile %q needs an absolute executable", h.ID)
			}
			p.Command, _ = exec.LookPath(h.Command)
		} else {
			recipe, ok := recipes[h.ID]
			if !ok || h.Args != nil {
				return nil, fmt.Errorf("ACP profile %q needs an explicit executable", h.ID)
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
	return out, nil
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
