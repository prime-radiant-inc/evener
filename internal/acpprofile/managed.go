package acpprofile

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/acpinstall"
)

const managedFile = "acp-harnesses-managed.toml"

type registryRow struct {
	Profile
	manual, registered, launchBlocked bool
}

func resolveCommand(name string, dirs []string) string {
	for _, dir := range dirs {
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path
		}
	}
	return ""
}

func managedIDs(root string) (map[string]bool, error) {
	var config struct {
		Enabled []string `toml:"enabled"`
	}
	md, err := toml.DecodeFile(filepath.Join(root, managedFile), &config)
	ids := map[string]bool{}
	if errors.Is(err, os.ErrNotExist) {
		return ids, nil
	}
	if err != nil {
		return nil, err
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		return nil, fmt.Errorf("unknown managed ACP registry key %q", keys[0])
	}
	for _, id := range config.Enabled {
		if _, ok := recipes[id]; !ok || ids[id] {
			return nil, fmt.Errorf("invalid managed ACP profile %q", id)
		}
		ids[id] = true
	}
	return ids, nil
}

func registry(root string) ([]registryRow, map[string]bool, error) {
	manual, policies, err := manualProfiles(root)
	if err != nil {
		return nil, nil, err
	}
	enabled, err := managedIDs(root)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]registryRow, 0, len(manual)+len(recipes))
	seen := map[string]bool{}
	for _, p := range manual {
		seen[p.ID] = true
		rows = append(rows, registryRow{Profile: p, manual: true, registered: true})
	}
	for _, id := range slices.Sorted(maps.Keys(recipes)) {
		if seen[id] {
			continue
		}
		p := recipes[id]
		p.ID = id
		p.Args = slices.Clone(p.Args)
		p.mcpTools = policies[id].tools
		p.mcpChildren = policies[id].children
		dir := filepath.Join(root, "harnesses", id, "bin")
		name := p.Command
		p.Command = resolveCommand(name, []string{dir})
		if p.Command != "" {
			p.binDir = dir
		} else {
			p.Command = resolveCommand(name, absolutePathEntries(os.Getenv("PATH")))
		}
		rows = append(rows, registryRow{Profile: p, registered: enabled[id], launchBlocked: p.binDir != "" && acpinstall.LaunchBlocked(root, id)})
	}
	return rows, enabled, nil
}

// InventoryEntry describes a harness without exposing its launch arguments or environment.
type InventoryEntry struct {
	ID, Label, ConfigPath, LoginCommand    string
	BuiltIn, Manual, Registered, Installed bool
	PrivateExecutable                      bool
	LaunchBlocked                          bool
}

var loginCommands = map[string][]string{
	"opencode":    {"opencode", "auth", "login"},
	"pi":          {"pi-acp", "--terminal-login"},
	"antigravity": {"agy", "acp", "--login"},
	"claude":      {"claude", "auth", "login"},
	"codex":       {"codex", "login"},
}

func (p Profile) loginCommand() string {
	args := loginCommands[p.ID]
	if p.Command == "" || len(args) == 0 {
		return ""
	}
	var dirs []string
	pathSuffix := ""
	if p.binDir != "" {
		// A directory containing the path separator cannot be one PATH entry.
		if strings.ContainsRune(p.binDir, os.PathListSeparator) {
			return ""
		}
		dirs = []string{p.binDir}
		pathSuffix = `"${PATH:+:$PATH}"`
	} else {
		dirs = absolutePathEntries(os.Getenv("PATH"))
	}
	args = slices.Clone(args)
	args[0] = resolveCommand(args[0], dirs)
	if args[0] == "" {
		return ""
	}
	return "PATH=" + shellquote.Literal(strings.Join(dirs, string(os.PathListSeparator))) + pathSuffix + " " + shellquote.Args(args...)
}

func Inventory(root string) ([]InventoryEntry, error) {
	rows, _, err := registry(root)
	if err != nil {
		return nil, err
	}
	result := make([]InventoryEntry, 0, len(rows))
	for _, row := range rows {
		result = append(result, inventoryEntry(root, row))
	}
	return result, nil
}

// Inspect resolves one harness id in the raw registry without building the
// whole inventory. found is false when no row names the id; an entry's
// Installed and LaunchBlocked facts are the same ones Inventory reports, so an
// admission check can tell a missing harness from a blocked installation.
func Inspect(root, id string) (entry InventoryEntry, found bool, err error) {
	rows, _, err := registry(root)
	if err != nil {
		return InventoryEntry{}, false, err
	}
	for _, row := range rows {
		if row.ID == id {
			return inventoryEntry(root, row), true, nil
		}
	}
	return InventoryEntry{}, false, nil
}

func inventoryEntry(root string, row registryRow) InventoryEntry {
	_, builtIn := recipes[row.ID]
	entry := InventoryEntry{ID: row.ID, Label: row.Label, BuiltIn: builtIn, Manual: row.manual, Registered: row.registered, Installed: row.Command != ""}
	entry.PrivateExecutable = row.binDir != ""
	entry.LaunchBlocked = row.launchBlocked
	if row.manual {
		entry.ConfigPath = filepath.Join(root, "acp-harnesses.toml")
	} else {
		entry.LoginCommand = row.loginCommand()
	}
	return entry
}

func Enable(root, id string) error  { return setEnabled(root, id, true) }
func Disable(root, id string) error { return setEnabled(root, id, false) }

func setEnabled(root, id string, enable bool) error {
	if !filepath.IsAbs(root) {
		return errors.New("ACP profile registry requires an absolute host state directory")
	}
	if _, ok := recipes[id]; !ok {
		return fmt.Errorf("unknown ACP recipe %q", id)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	// The stable lock covers the entire read-modify-publish cycle, including after rename.
	lock, err := os.OpenFile(filepath.Join(root, managedFile+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := lockRegistry(lock); err != nil {
		return err
	}
	rows, ids, err := registry(root)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ID == id {
			if row.manual {
				return fmt.Errorf("ACP profile %q belongs to the manual registry", id)
			}
			if enable && row.Command == "" {
				return fmt.Errorf("ACP profile %q: %w", id, os.ErrNotExist)
			}
			break
		}
	}
	if ids[id] == enable {
		return nil
	}
	if enable {
		ids[id] = true
	} else {
		delete(ids, id)
	}
	data, err := toml.Marshal(map[string][]string{"enabled": slices.Sorted(maps.Keys(ids))})
	if err != nil {
		return err
	}
	return fsatomic.Write(filepath.Join(root, managedFile), data, 0600)
}
