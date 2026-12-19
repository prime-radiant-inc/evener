package hostprovision

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/launchconfig"
)

// UserFileOutcome records what an apply call did with one user-file item.
// Action matches the wire's ProvisionResultAction vocabulary.
type UserFileOutcome struct {
	Name   string
	Action string
	Reason string
}

// MCPServerUpdate is one incoming global mcp.json server entry.
type MCPServerUpdate struct {
	Name      string
	RawJSON   json.RawMessage
	Overwrite bool
}

// ReadGlobalMCPServers returns the top-level mcpServers entries of
// <configRoot>/mcp.json. An absent file is an empty map.
func ReadGlobalMCPServers(configRoot string) (map[string]json.RawMessage, error) {
	_, servers, exists, err := readMCPDocument(filepath.Join(configRoot, "mcp.json"))
	if err != nil {
		return nil, err
	}
	if !exists {
		return map[string]json.RawMessage{}, nil
	}
	return servers, nil
}

// CanonicalJSONDigest hashes a JSON value after canonicalizing whitespace and
// object key order. Invalid JSON is an error.
func CanonicalJSONDigest(raw json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("canonicalize JSON: %w", err)
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("canonicalize JSON: %w", err)
	}
	return SHA256Hex(canonical), nil
}

// MCPServerWireDigest is the digest of one mcp.json server entry for the wire
// inventory, with credential values and secret URL parts replaced so it cannot
// serve as an offline dictionary oracle; the local merge keeps CanonicalJSONDigest.
func MCPServerWireDigest(raw json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("canonicalize JSON: %w", err)
	}
	scrubMCPServerForDigest(v)
	scrubbed, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("canonicalize JSON: %w", err)
	}
	return CanonicalJSONDigest(scrubbed)
}

// MCPServerDigestRedacted reports whether MCPServerWireDigest scrubbed a
// credential value or secret URL part, so a matching wire digest cannot prove
// the authored entry equals the host's.
func MCPServerDigestRedacted(raw json.RawMessage) (bool, error) {
	wire, err := MCPServerWireDigest(raw)
	if err != nil {
		return false, err
	}
	full, err := CanonicalJSONDigest(raw)
	if err != nil {
		return false, err
	}
	return wire != full, nil
}

// scrubMCPServerForDigest redacts URL secret parts, header and env values
// (keeping each key and its empty-vs-present identity), and argument credentials.
func scrubMCPServerForDigest(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	for key, value := range m {
		switch {
		case strings.EqualFold(key, "url"):
			if rawURL, ok := value.(string); ok && rawURL != "" {
				m[key] = ScrubURL(rawURL)
			}
		case strings.EqualFold(key, "headers"), strings.EqualFold(key, "env"):
			values, _ := value.(map[string]any)
			for entryKey, entryValue := range values {
				if text, ok := entryValue.(string); ok && text != "" {
					values[entryKey] = "[redacted]"
				}
			}
		case strings.EqualFold(key, "args"):
			args, _ := value.([]any)
			ScrubMCPArgs(args)
		}
	}
	scrubMCPOAuthForDigest(m)
}

// scrubMCPOAuthForDigest redacts non-empty OAuth credentials and strips
// secret URL parts from OAuth URLs, leaving an absent oauth object untouched.
func scrubMCPOAuthForDigest(m map[string]any) {
	for key, value := range m {
		if !strings.EqualFold(key, "oauth") {
			continue
		}
		oauth, ok := value.(map[string]any)
		if !ok || oauth == nil {
			continue
		}
		for field, fieldValue := range oauth {
			text, ok := fieldValue.(string)
			if !ok || text == "" {
				continue
			}
			switch {
			case strings.EqualFold(field, "clientSecret"):
				oauth[field] = "[redacted]"
			case strings.EqualFold(field, "clientMetadataUrl"), strings.EqualFold(field, "redirectUri"):
				oauth[field] = ScrubURL(text)
			}
		}
	}
}

var credentialArgFlags = []string{"authorization", "header", "bearer", "token", "secret", "password", "key", "api-key"}

// ScrubMCPArgs redacts URL parts, --flag=value credentials, and a bare flag's value.
func ScrubMCPArgs(args []any) {
	for i := 0; i < len(args); i++ {
		text, ok := args[i].(string)
		if !ok {
			continue
		}
		if strings.Contains(text, "://") {
			args[i] = ScrubURL(text)
			continue
		}
		flag, _, isPair := strings.Cut(text, "=")
		name := strings.ToLower(strings.TrimLeft(flag, "-"))
		if !slices.Contains(credentialArgFlags, name) && !launchconfig.IsCredentialEnvKey(name) {
			continue
		}
		if isPair {
			args[i] = flag + "=[redacted]"
			continue
		}
		args[i] = "[redacted]"
		if i+1 < len(args) {
			args[i+1] = "[redacted]"
			i++
		}
	}
}

// MergeGlobalMCPServers merges selected server entries into
// <configRoot>/mcp.json, preserving unknown top-level keys and remote-only
// servers. The write is atomic, follows a dotfiles symlink, and keeps the
// existing mode; a newly created file is 0o600.
// Callers serialize concurrent remote applies.
func MergeGlobalMCPServers(configRoot string, incoming []MCPServerUpdate) ([]UserFileOutcome, error) {
	if len(incoming) == 0 {
		return nil, nil
	}
	mcpPath := filepath.Join(configRoot, "mcp.json")
	doc, servers, exists, err := readMCPDocument(mcpPath)
	if err != nil {
		return nil, err
	}
	if !exists {
		doc = map[string]json.RawMessage{}
	}

	outcomes := make([]UserFileOutcome, 0, len(incoming))
	changed := false
	for _, update := range incoming {
		outcome := UserFileOutcome{Name: update.Name}
		switch {
		case update.Name == "":
			outcome.Action = ActionFailed
			outcome.Reason = "server name is empty"
		case !json.Valid(update.RawJSON):
			outcome.Action = ActionFailed
			outcome.Reason = "server entry is not valid JSON"
		default:
			if err := mcpconfig.ValidateServerJSON(update.Name, update.RawJSON); err != nil {
				outcome.Action = ActionFailed
				outcome.Reason = err.Error()
				break
			}
			existing, ok := servers[update.Name]
			if !ok {
				servers[update.Name] = update.RawJSON
				outcome.Action = ActionAdded
				changed = true
				break
			}
			same, err := sameJSON(existing, update.RawJSON)
			if err != nil {
				outcome.Action = ActionFailed
				outcome.Reason = err.Error()
				break
			}
			switch {
			case same:
				outcome.Action = ActionUnchanged
			case !update.Overwrite:
				outcome.Action = ActionSkipped
				outcome.Reason = "host already defines a different entry; overwrite was not requested"
			default:
				servers[update.Name] = update.RawJSON
				outcome.Action = ActionUpdated
				changed = true
			}
		}
		outcomes = append(outcomes, outcome)
	}
	if !changed {
		return outcomes, nil
	}

	marshaledServers, err := json.Marshal(servers)
	if err != nil {
		return outcomes, fmt.Errorf("marshal mcpServers: %w", err)
	}
	// The launch-time decoder matches "mcpServers" case-insensitively, so drop
	// every case variant before writing one canonical key.
	for key := range doc {
		if strings.EqualFold(key, "mcpServers") {
			delete(doc, key)
		}
	}
	doc["mcpServers"] = marshaledServers
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return outcomes, fmt.Errorf("marshal mcp.json: %w", err)
	}
	data = append(data, '\n')

	perm := os.FileMode(0o600)
	if info, statErr := os.Stat(mcpPath); statErr == nil {
		perm = info.Mode().Perm()
	}
	target, err := resolveWriteTarget(mcpPath)
	if err != nil {
		return outcomes, fmt.Errorf("resolve mcp.json: %w", err)
	}
	if err := fsatomic.Write(target, data, perm); err != nil {
		return outcomes, fmt.Errorf("write mcp.json: %w", err)
	}
	return outcomes, nil
}

// mcpServersFile mirrors agent/mcpconfig's mcp.json decoding, so a case variant
// of "mcpServers" resolves exactly as it does at launch time.
type mcpServersFile struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"` //nolint:tagliatelle // upstream .mcp.json key spelling
}

func readMCPDocument(mcpPath string) (map[string]json.RawMessage, map[string]json.RawMessage, bool, error) {
	data, err := os.ReadFile(mcpPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, map[string]json.RawMessage{}, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("read mcp.json: %w", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, true, fmt.Errorf("parse mcp.json: %w", err)
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	var typed mcpServersFile
	if err := json.Unmarshal(data, &typed); err != nil {
		return nil, nil, true, fmt.Errorf("parse mcp.json mcpServers: %w", err)
	}
	servers := typed.MCPServers
	if servers == nil {
		servers = map[string]json.RawMessage{}
	}
	return doc, servers, true, nil
}

func sameJSON(a, b json.RawMessage) (bool, error) {
	ah, err := CanonicalJSONDigest(a)
	if err != nil {
		return false, err
	}
	bh, err := CanonicalJSONDigest(b)
	if err != nil {
		return false, err
	}
	return ah == bh, nil
}
