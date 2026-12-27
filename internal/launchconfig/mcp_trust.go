package launchconfig

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/identifier"
)

var (
	// ErrChangedSinceReview means the file is no longer the one that was shown.
	ErrChangedSinceReview = errors.New("file changed since review")
	// ErrUnreviewed means saving would replace a file the user has not approved.
	ErrUnreviewed = errors.New("review and approve .evener/launch.local.toml before changing it, or delete it")

	errNoApprovalRecord = errors.New("launchconfig: no user config root to record the approval in")
)

// mcpTrustState compares content with the decisions recorded for the project at
// projectDir. Anything that cannot be established is untrusted.
func mcpTrustState(stateRoot, projectDir, hash string) TrustState {
	paths, err := PathsFor(stateRoot, projectDir)
	if err != nil || paths.Meta == "" {
		return TrustUntrusted
	}
	meta, err := LoadMeta(paths.Meta)
	if err != nil {
		return TrustUntrusted
	}
	return ComputeTrustState(hash, meta.MCPTrust)
}

// ApprovedProjectMCP answers mcpconfig's approval question from the decisions
// recorded under stateRoot. It reads the record on every call, so an approval
// made while a process runs applies to the next session it starts.
func ApprovedProjectMCP(stateRoot string) mcpconfig.ProjectApproval {
	return func(projectDir string, data []byte) bool {
		return mcpTrustState(stateRoot, projectDir, mcpconfig.ConfigDigest(data)) == TrustTrusted
	}
}

// MCPStatus reports the .evener/mcp.json a session in cwd would read and whether
// the user approved it.
func MCPStatus(stateRoot, cwd string) (*RepoStatus, error) {
	path := ownMCPPath(cwd)
	if path == "" {
		return &RepoStatus{Trust: TrustAbsent}, nil
	}
	return mcpFileStatus(stateRoot, cwd, path)
}

func ownMCPPath(cwd string) string {
	return mcpconfig.ProjectConfigPath(execenv.NewLocalExecutionEnvironment(cwd))
}

// mcpFileTrustState evaluates the TrustState of one MCP config file at path.
// Approved hashes remain project-wide across branch switches, while per-file
// keys in MetaTrust.Files distinguish an edit to a previously approved file
// (TrustChanged) from a never-reviewed file (TrustUntrusted). Existing records
// saved before Files existed attribute prior hashes to .evener/mcp.json.
func mcpFileTrustState(stateRoot, cwd, path, hash string) TrustState {
	if hash == "" {
		return TrustAbsent
	}
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil || paths.Meta == "" {
		return TrustUntrusted
	}
	meta, err := LoadMeta(paths.Meta)
	if err != nil {
		return TrustUntrusted
	}
	state := ComputeTrustState(hash, meta.MCPTrust)
	if state != TrustChanged {
		return state
	}
	if len(meta.MCPTrust.Files) > 0 {
		if _, ok := meta.MCPTrust.Files[mcpFileKey(cwd, path)]; ok {
			return TrustChanged
		}
		return TrustUntrusted
	}
	if own := ownMCPPath(cwd); own != "" && mcpFileKey(cwd, path) == mcpFileKey(cwd, own) {
		return TrustChanged
	}
	return TrustUntrusted
}

func mcpFileKey(cwd, path string) string {
	canonPath := canonicalOrClean(path)
	var root string
	if project, err := identifier.ResolveProject(cwd); err == nil && project.CanonicalPath != "" {
		root = canonicalOrClean(project.CanonicalPath)
	} else if own := ownMCPPath(cwd); own != "" {
		root = canonicalOrClean(filepath.Dir(filepath.Dir(own)))
	} else {
		root = canonicalOrClean(cwd)
	}
	if root != "" && identifier.PathUnder(canonPath, root) {
		if rel, err := filepath.Rel(root, canonPath); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(canonPath)
}

func canonicalOrClean(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	trimmed := strings.TrimRight(path, `/\`)
	if i := strings.LastIndexAny(trimmed, `/\`); i >= 0 {
		base := trimmed[i+1:]
		if base != "" && base != "." && base != ".." {
			parent := trimmed[:i]
			if parent == "" {
				parent = string(trimmed[i])
			}
			if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
				return filepath.Join(resolvedParent, base)
			}
		}
	}
	return filepath.Clean(path)
}

// NamedMCPStatuses reports the MCP config files that launch files name in cwd's
// project, given as Resolved.ProjectMCPConfigs. It reports each once and leaves
// out missing ones and the .evener/mcp.json that MCPStatus covers. The error joins
// the files that could not be read, and the rest are still reported.
func NamedMCPStatuses(stateRoot, cwd string, paths []string) ([]*RepoStatus, error) {
	var statuses []*RepoStatus
	var unreadable []error
	seen := map[string]bool{}
	if own := ownMCPPath(cwd); own != "" {
		seen[canonicalOrClean(own)] = true
	}
	for _, path := range paths {
		key := canonicalOrClean(path)
		if seen[key] {
			continue
		}
		status, err := mcpFileStatus(stateRoot, cwd, path)
		if err != nil {
			unreadable = append(unreadable, err)
			continue
		}
		if status.Trust == TrustAbsent {
			continue
		}
		seen[key] = true
		statuses = append(statuses, status)
	}
	return statuses, errors.Join(unreadable...)
}

// MCPStatuses reports every MCP config file of cwd's project: .evener/mcp.json,
// then those its approved launch files name. Missing files are left out. An error
// covers only the files that could not be read.
func MCPStatuses(stateRoot, cwd string) ([]*RepoStatus, error) {
	var statuses []*RepoStatus
	own, ownErr := MCPStatus(stateRoot, cwd)
	if ownErr == nil && own.Trust != TrustAbsent {
		statuses = append(statuses, own)
	}
	// Launch settings that cannot be resolved name no file a session would use.
	resolved, err := ResolveForMCPListing(stateRoot, cwd)
	if err != nil {
		return statuses, ownErr
	}
	named, namedErr := NamedMCPStatuses(stateRoot, cwd, resolved.ProjectMCPConfigs)
	return append(statuses, named...), errors.Join(ownErr, namedErr)
}

func mcpFileStatus(stateRoot, cwd, path string) (*RepoStatus, error) {
	data, err := execenv.ReadFileCapped(path)
	if errors.Is(err, os.ErrNotExist) {
		return &RepoStatus{Path: path, Trust: TrustAbsent}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	status := &RepoStatus{Path: path, Hash: mcpconfig.ConfigDigest(data)}
	status.Trust = mcpFileTrustState(stateRoot, cwd, path, status.Hash)
	if status.Trust != TrustTrusted {
		status.Preview = previewText(data)
	}
	return status, nil
}

// MCPDiagnostics renders the diagnostics about launch settings that MCP discovery
// reads: the MCP fields, the plugin dirs and selection, the env map (including a
// single refused key, whose Field is env.NAME), an unusable project settings file
// in the user's state directory, and a project launch file that is left out while
// it is unusable or unapproved. ResolveForMCPListing succeeds without any of
// these, so they explain a server list shorter than the configuration suggests.
// A left-out file that declares none of them cannot shorten it and is not listed.
func (r Resolved) MCPDiagnostics() []string {
	var out []string
	for _, d := range r.Diagnostics {
		switch {
		case d.Field == MCPConfigsField,
			d.Field == MCPsField,
			d.Field == EnvField,
			strings.HasPrefix(d.Field, EnvField+"."),
			d.Field == "plugin_dirs",
			d.Field == "enabled_plugins",
			d.Field == legacyProjectLaunchFile,
			d.Field == RepoLaunchConfigFile && r.Repo.AffectsMCP,
			d.Field == ProjectLaunchConfigFile && r.Local.AffectsMCP:
			out = append(out, fmt.Sprintf("launch config %s %s: %s", d.Layer, d.Field, d.Message))
		}
	}
	return out
}

// MCPAwaitsApproval reports whether cwd's project has an MCP config file that is
// not in use because the user has not approved it.
func MCPAwaitsApproval(stateRoot, cwd string) bool {
	statuses, _ := MCPStatuses(stateRoot, cwd)
	return slices.ContainsFunc(statuses, func(s *RepoStatus) bool { return s.Trust != TrustTrusted })
}

// ApproveMCP records as approved the project's MCP config file whose content is
// what hash names.
func ApproveMCP(stateRoot, cwd, hash string, now time.Time) error {
	statuses, err := MCPStatuses(stateRoot, cwd)
	if !slices.ContainsFunc(statuses, func(s *RepoStatus) bool { return s.Hash == hash }) {
		switch {
		case err != nil:
			return err
		case len(statuses) == 0:
			return errors.New("no MCP config file in this project")
		}
		return ErrChangedSinceReview
	}
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		return err
	}
	if paths.Meta == "" {
		return errNoApprovalRecord
	}
	return UpdateMeta(paths.Meta, cwd, now, func(m *Meta) {
		m.MCPTrust = approveMCPTrust(m.MCPTrust, hash, statuses, cwd, now)
	})
}

func approveMCPTrust(t MetaTrust, hash string, statuses []*RepoStatus, cwd string, at time.Time) MetaTrust {
	files := make(map[string]string)
	if t.Decision == "trusted" {
		if len(t.Files) > 0 {
			files = maps.Clone(t.Files)
		} else if prev := trustHashes(t); len(prev) > 0 {
			if own := ownMCPPath(cwd); own != "" {
				files[mcpFileKey(cwd, own)] = prev[len(prev)-1]
			}
		}
	}
	approved := t.Approve(hash, at)
	alreadyApproved := trustHashes(approved)
	for _, s := range statuses {
		if s.Hash != "" && slices.Contains(alreadyApproved, s.Hash) {
			files[mcpFileKey(cwd, s.Path)] = s.Hash
		}
	}
	if len(files) > 0 {
		approved.Files = files
	}
	return approved
}
