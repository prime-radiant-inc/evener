package launchconfig

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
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

// MCPStatus reports the project's MCP config file a session in cwd would read and
// whether the user approved it. Beside .evener/mcp.json, a project has the files in
// it that its approved launch files name. The first one that awaits approval is
// reported, so approving each in turn reaches them all.
func MCPStatus(stateRoot, cwd string) (*RepoStatus, error) {
	var files []string
	own := mcpconfig.ProjectConfigPath(execenv.NewLocalExecutionEnvironment(cwd))
	if own != "" {
		files = append(files, own)
	}
	// Launch settings that cannot be resolved name no file a session would use.
	if resolved, err := ResolveForMCPListing(stateRoot, cwd); err == nil {
		files = append(files, resolved.ProjectMCPConfigs...)
	}
	reported := &RepoStatus{Trust: TrustAbsent}
	var unreadable error
	for _, path := range files {
		status, err := mcpFileStatus(stateRoot, cwd, path)
		if err == nil && path != own && status.Trust == TrustChanged {
			// The project's files share one record, which cannot tell a named
			// file's edit from its first review.
			status.Trust = TrustUntrusted
		}
		switch {
		case err != nil:
			unreadable = cmp.Or(unreadable, err)
		case status.Trust != TrustAbsent && status.Trust != TrustTrusted:
			return status, nil
		case reported.Trust == TrustAbsent:
			reported = status
		}
	}
	if unreadable != nil {
		return nil, unreadable
	}
	return reported, nil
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
	status.Trust = mcpTrustState(stateRoot, cwd, status.Hash)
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
	status, err := MCPStatus(stateRoot, cwd)
	return err == nil && status.Trust != TrustAbsent && status.Trust != TrustTrusted
}

// ApproveMCP records the file MCPStatus reports as approved, provided its content is
// still what hash names.
func ApproveMCP(stateRoot, cwd, hash string, now time.Time) error {
	status, err := MCPStatus(stateRoot, cwd)
	if err != nil {
		return err
	}
	if status.Trust == TrustAbsent {
		return errors.New("no MCP config file in this project")
	}
	if status.Hash != hash {
		return ErrChangedSinceReview
	}
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		return err
	}
	if paths.Meta == "" {
		return errNoApprovalRecord
	}
	return UpdateMeta(paths.Meta, cwd, now, func(m *Meta) { m.MCPTrust = m.MCPTrust.Approve(hash, now) })
}
