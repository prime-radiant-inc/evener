package acpprofile

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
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
	nodePath                          string
	// shadowed holds the non-chosen copies of the agent and, for a node-based
	// connector, of Node.
	shadowed []Candidate
}

// installPointers names the vendor source that installs each operator-owned
// program an agent or connector needs: an agent, and the Node runtime a
// node-based connector runs on. A connector itself is Evener's, so it carries
// no pointer: Settings installs it.
var installPointers = map[string]string{
	"claude":   "https://www.npmjs.com/package/@anthropic-ai/claude-code",
	"codex":    "https://www.npmjs.com/package/@openai/codex",
	"pi":       "https://github.com/earendil-works/pi",
	"opencode": "https://github.com/anomalyco/opencode",
	"agy":      "https://antigravity.google/docs/cli/acp",
	"node":     "https://nodejs.org/",
}

func connectorRecipe(id string) bool {
	_, _, ok := acpinstall.Connector(id)
	return ok
}

// MissingFact names a program a harness needs and the vendor source that
// installs it. Connectors carry no install pointer.
type MissingFact struct {
	Program string `json:"program"`
	Install string `json:"install,omitempty"`
}

// MissingError reports a registered harness that cannot launch because a
// program it needs does not resolve.
type MissingError struct {
	ID      string
	Missing MissingFact
}

func (e *MissingError) Error() string {
	return fmt.Sprintf("ACP profile %q needs %s: %v", e.ID, e.Missing.Program, os.ErrNotExist)
}

func (e *MissingError) Unwrap() error { return os.ErrNotExist }

// installed reports whether the row can launch. missing() owns every program a
// launch needs, so Installed and the typed missing fact always agree.
func (r registryRow) installed() bool {
	return r.Command != "" && r.missing() == nil
}

// missing names the first operator program that keeps this row from
// launching. A connector is Evener's own publication, so its absence is the
// row's installable state and never ends the search: a row with no connector
// still reports the agent or Node it lacks.
func (r registryRow) missing() *MissingFact {
	if r.manual {
		return nil
	}
	if !connectorRecipe(r.ID) {
		// A native harness's command is the agent.
		if r.Command == "" {
			return missingFact(recipes[r.ID].Command)
		}
		return nil
	}
	if r.agentPath == "" {
		return missingFact(r.Agent)
	}
	if acpinstall.ConnectorNeedsNode(r.ID) && r.nodePath == "" {
		return missingFact("node")
	}
	return nil
}

func missingFact(program string) *MissingFact {
	return &MissingFact{Program: program, Install: installPointers[program]}
}

func resolveCommand(name string, dirs []string) string {
	chosen, _ := walkCandidates(name, dirs)
	return chosen
}

func managedIDs(path string) (map[string]bool, error) {
	var config struct {
		Enabled []string `toml:"enabled"`
	}
	md, err := toml.DecodeFile(path, &config)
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
	if !filepath.IsAbs(root) {
		return nil, nil, errors.New("ACP profile registry requires an absolute host state directory")
	}
	manualPath := filepath.Join(root, "acp-harnesses.toml")
	manual, policies, err := manualProfiles(manualPath)
	if err != nil {
		return nil, nil, registryFileError(manualPath, err)
	}
	managedPath := filepath.Join(root, managedFile)
	enabled, err := managedIDs(managedPath)
	if err != nil {
		return nil, nil, registryFileError(managedPath, err)
	}
	rows := make([]registryRow, 0, len(manual)+len(recipes))
	seen := map[string]bool{}
	for _, p := range manual {
		seen[p.ID] = true
		rows = append(rows, registryRow{Profile: p, manual: true, registered: true})
	}
	dirs := absolutePathEntries(os.Getenv("PATH"))
	// Node is resolved once per registry read; only node-based connector rows
	// carry the result.
	nodePath, nodeShadowed := walkCandidates("node", dirs)
	for _, id := range slices.Sorted(maps.Keys(recipes)) {
		if seen[id] {
			continue
		}
		p := recipes[id]
		p.ID = id
		p.Args = slices.Clone(p.Args)
		p.mcpTools = policies[id].tools
		p.mcpMode = policies[id].mode
		p.mcpChildren = policies[id].children
		dir := filepath.Join(root, "harnesses", id, "bin")
		var shadowed []Candidate
		if connectorRecipe(id) {
			// The connector is Evener's and resolves only from its managed
			// directory; the agent is the operator's and resolves on PATH.
			p.Command = resolveCommand(p.Command, []string{dir})
			if p.Command != "" {
				p.binDir = dir
			}
			p.agentPath, shadowed = walkCandidates(p.Agent, dirs)
		} else {
			// A native harness has no connector: the agent is the command.
			p.Command, shadowed = walkCandidates(p.Command, dirs)
			p.agentPath = p.Command
		}
		row := registryRow{Profile: p, registered: enabled[id], launchBlocked: p.binDir != "" && acpinstall.LaunchBlocked(root, id)}
		if acpinstall.ConnectorNeedsNode(id) {
			row.nodePath = nodePath
			shadowed = append(shadowed, nodeShadowed...)
		}
		row.shadowed = shadowed
		rows = append(rows, row)
	}
	return rows, enabled, nil
}

// InventoryEntry describes a harness without exposing its launch arguments or environment.
type InventoryEntry struct {
	ID, Label, ConfigPath, LoginCommand    string
	BuiltIn, Manual, Registered, Installed bool
	ManagedConnector                       bool
	LaunchBlocked                          bool
	Connector, ConnectorVersion            string
	Agent, AgentPath, AgentSource          string
	// ConfiguredCommand is a manual entry's command: the resolved executable
	// when it exists, otherwise the path the entry names.
	ConfiguredCommand string
	Node              string
	Shadowed          []Candidate
	Missing           *MissingFact
	Leftover          bool
	Fingerprint       string
	TurnLoginRequired bool
	MCPMode           string
	FullModeSupported bool
}

var loginCommands = map[string][]string{
	"opencode":    {"opencode", "auth", "login"},
	"pi":          {"pi"},
	"antigravity": {"agy", "acp", "--login"},
	"claude":      {"claude", "auth", "login"},
	"codex":       {"codex", "login"},
}

func (p Profile) loginCommand(dirs []string) string {
	args := loginCommands[p.ID]
	if p.Command == "" || len(args) == 0 {
		return ""
	}
	args = slices.Clone(args)
	args[0] = resolveCommand(args[0], dirs)
	if args[0] == "" {
		return ""
	}
	return "PATH=" + shellquote.Literal(strings.Join(dirs, string(os.PathListSeparator))) + " " + shellquote.Args(args...)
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
	entry := InventoryEntry{
		ID:                row.ID,
		Label:             row.Label,
		BuiltIn:           builtIn,
		Manual:            row.manual,
		Registered:        row.registered,
		Installed:         row.installed(),
		MCPMode:           row.MCPMode(),
		FullModeSupported: row.SupportsFullMode(),
	}
	entry.ManagedConnector = row.binDir != ""
	entry.LaunchBlocked = row.launchBlocked
	// These two facts describe the profile Lookup would return, so they share
	// its exact admission guard.
	if row.registered && !row.launchBlocked && entry.Installed {
		entry.Fingerprint = row.Fingerprint()
		entry.TurnLoginRequired = row.TurnObservation(root).LoginRequired()
	}
	if builtIn {
		entry.Leftover = acpinstall.Leftover(root, row.ID)
	}
	if row.manual {
		entry.ConfigPath = filepath.Join(root, "acp-harnesses.toml")
		entry.AgentSource = "manual"
		entry.Agent, entry.AgentPath = row.Agent, row.agentPath
		entry.ConfiguredCommand = cmp.Or(row.Command, row.configured)
		return entry
	}
	entry.Agent, entry.AgentPath, entry.AgentSource = row.Agent, row.agentPath, "path"
	if _, version, ok := acpinstall.Connector(row.ID); ok {
		entry.ConnectorVersion = version
		if row.Command != "" {
			entry.Connector = row.Command
		}
	}
	entry.Node, entry.Shadowed = row.nodePath, row.shadowed
	entry.Missing = row.missing()
	entry.LoginCommand = row.loginCommand(absolutePathEntries(os.Getenv("PATH")))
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
			if enable && !row.installed() {
				program := recipes[id].Command
				if missing := row.missing(); missing != nil {
					program = missing.Program
				}
				return fmt.Errorf("ACP profile %q needs %s: %w", id, program, os.ErrNotExist)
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

// ErrUnknownProfile is returned by SetMCPMode when no built-in or manual
// profile matches the requested id.
var ErrUnknownProfile = errors.New("unknown ACP profile")

// ErrFullModeUnsupported is returned by SetMCPMode when the named harness does
// not have a full-tools mode adapter.
var ErrFullModeUnsupported = errors.New("harness does not support full-tools mode")

// SetMCPMode updates [mcp.<id>] mode in acp-harnesses.toml under root while
// preserving all existing [[harness]] entries, sibling [mcp.*] tables, and
// other keys (tools, children) inside [mcp.<id>].
func SetMCPMode(root, id, mode string) error {
	if !filepath.IsAbs(root) {
		return errors.New("ACP profile registry requires an absolute host state directory")
	}
	if !ValidID(id) {
		return fmt.Errorf("invalid ACP profile id %q", id)
	}
	if mode != MCPModeTraditional && mode != MCPModeFull {
		return fmt.Errorf("invalid ACP MCP mode %q", mode)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	manualPath := filepath.Join(root, "acp-harnesses.toml")
	lock, err := os.OpenFile(manualPath+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := lockRegistry(lock); err != nil {
		return err
	}
	entry, found, err := Inspect(root, id)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w %q", ErrUnknownProfile, id)
	}
	if !entry.FullModeSupported {
		return fmt.Errorf("ACP profile %q: %w", id, ErrFullModeUnsupported)
	}

	raw, err := os.ReadFile(manualPath)
	fileExists := true
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return registryFileError(manualPath, err)
		}
		fileExists = false
	}
	doc := map[string]any{}
	if fileExists {
		if _, err := toml.Decode(string(raw), &doc); err != nil {
			return registryFileError(manualPath, err)
		}
	}
	var mcpTable map[string]any
	if existing, ok := doc["mcp"]; ok {
		typed, ok := existing.(map[string]any)
		if !ok {
			return registryFileError(manualPath, errors.New("mcp section is not a table"))
		}
		mcpTable = typed
	} else {
		mcpTable = map[string]any{}
	}
	var block map[string]any
	hadBlock := false
	if existing, ok := mcpTable[id]; ok {
		typed, ok := existing.(map[string]any)
		if !ok {
			return registryFileError(manualPath, fmt.Errorf("[mcp.%s] is not a table", id))
		}
		for key := range typed {
			if key != "tools" && key != "mode" && key != "children" {
				return registryFileError(manualPath, fmt.Errorf("unknown [mcp.%s] key %q", id, key))
			}
		}
		block = typed
		hadBlock = true
	}
	if block == nil {
		block = map[string]any{}
	}
	existingMode, hasModeKey := block["mode"]
	if mode == MCPModeFull {
		if hadBlock && existingMode == MCPModeFull {
			return nil
		}
	} else {
		if !hadBlock || !hasModeKey {
			return nil
		}
	}

	// Prefer a surgical text edit so operator comments, commented-out entries,
	// key order, and formatting survive every toggle byte-for-byte. Verify the
	// resulting TOML decodes with the requested mode before writing; fall back
	// to structured re-encoding only for non-standard table forms (such as an
	// inline table under [mcp]).
	var data []byte
	patched, ok := patchMCPModeTOML(raw, id, mode, hadBlock)
	if ok && verifyPatchedMCPMode(patched, id, mode) {
		data = patched
	} else {
		if mode == MCPModeFull {
			block["mode"] = MCPModeFull
			mcpTable[id] = block
			doc["mcp"] = mcpTable
		} else {
			delete(block, "mode")
			if len(block) == 0 {
				delete(mcpTable, id)
			} else {
				mcpTable[id] = block
			}
			if len(mcpTable) == 0 {
				delete(doc, "mcp")
			} else {
				doc["mcp"] = mcpTable
			}
		}
		if len(doc) > 0 {
			encoded, err := toml.Marshal(doc)
			if err != nil {
				return err
			}
			data = encoded
		}
		if !verifyPatchedMCPMode(data, id, mode) {
			return registryFileError(manualPath, fmt.Errorf("updated [mcp.%s] mode did not verify", id))
		}
	}

	// Follow symlinks (e.g., dotfiles-managed acp-harnesses.toml) so atomic
	// rename lands on the managed target instead of replacing the symlink.
	target := manualPath
	resolved, err := filepath.EvalSymlinks(manualPath)
	switch {
	case err == nil:
		target = resolved
	case !errors.Is(err, fs.ErrNotExist):
		return registryFileError(manualPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	perm := os.FileMode(0o600)
	if info, statErr := os.Stat(target); statErr == nil && info.Mode().Perm() != 0 {
		perm = info.Mode().Perm()
	}
	if err := fsatomic.Write(target, data, perm); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return err
	}
	return nil
}

// verifyPatchedMCPMode decodes candidate acp-harnesses.toml bytes through the
// same parser rules as manualProfiles and confirms that id's effective MCP mode
// equals wantMode.
func verifyPatchedMCPMode(data []byte, id, wantMode string) bool {
	var config struct {
		MCP     toml.Primitive `toml:"mcp"`
		Harness []struct {
			ID, Label, Command string
			Args, Env          []string
		}
	}
	md, err := toml.Decode(string(data), &config)
	if err != nil {
		return false
	}
	keys := slices.DeleteFunc(md.Undecoded(), func(key toml.Key) bool {
		return len(key) > 0 && key[0] == "mcp"
	})
	if len(keys) > 0 {
		return false
	}
	gotMode := MCPModeTraditional
	if md.IsDefined("mcp") {
		var blocks map[string]toml.Primitive
		if err := md.PrimitiveDecode(config.MCP, &blocks); err != nil {
			return false
		}
		if block, ok := blocks[id]; ok {
			policy, valid := decodeMCPBlock(&md, block)
			if !valid {
				return false
			}
			if policy.mode == MCPModeFull {
				gotMode = MCPModeFull
			}
		}
	}
	return gotMode == wantMode
}
