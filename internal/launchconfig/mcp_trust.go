package launchconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// mcpTrustState compares content with the decision recorded for the project the
// file at path belongs to. Anything that cannot be established is untrusted.
func mcpTrustState(stateRoot, path, hash string) TrustState {
	paths, err := PathsFor(stateRoot, filepath.Dir(filepath.Dir(path)))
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
	return func(path string, data []byte) bool {
		return mcpTrustState(stateRoot, path, mcpconfig.ConfigDigest(data)) == TrustTrusted
	}
}

// MCPStatus reports the .evener/mcp.json a session in cwd would read and whether
// the user approved it.
func MCPStatus(stateRoot, cwd string) (*RepoStatus, error) {
	path := mcpconfig.ProjectConfigPath(execenv.NewLocalExecutionEnvironment(cwd))
	if path == "" {
		return &RepoStatus{Trust: TrustAbsent}, nil
	}
	data, err := execenv.ReadFileCapped(path)
	if errors.Is(err, os.ErrNotExist) {
		return &RepoStatus{Path: path, Trust: TrustAbsent}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	status := &RepoStatus{Path: path, Hash: mcpconfig.ConfigDigest(data)}
	status.Trust = mcpTrustState(stateRoot, path, status.Hash)
	if status.Trust != TrustTrusted {
		status.Preview = previewText(data)
	}
	return status, nil
}

// MCPAwaitsApproval reports whether cwd's project has an .evener/mcp.json that is
// not in use because the user has not approved it.
func MCPAwaitsApproval(stateRoot, cwd string) bool {
	status, err := MCPStatus(stateRoot, cwd)
	return err == nil && status.Trust != TrustAbsent && status.Trust != TrustTrusted
}

// ApproveMCP records the project's .evener/mcp.json as approved, provided its
// content is still what hash names.
func ApproveMCP(stateRoot, cwd, hash string, now time.Time) error {
	status, err := MCPStatus(stateRoot, cwd)
	if err != nil {
		return err
	}
	if status.Trust == TrustAbsent {
		return errors.New("no .evener/mcp.json in this project")
	}
	if status.Hash != hash {
		return ErrChangedSinceReview
	}
	projectDir := filepath.Dir(filepath.Dir(status.Path))
	paths, err := PathsFor(stateRoot, projectDir)
	if err != nil {
		return err
	}
	if paths.Meta == "" {
		return errNoApprovalRecord
	}
	return UpdateMeta(paths.Meta, projectDir, now, func(m *Meta) { m.MCPTrust = m.MCPTrust.Approve(hash, now) })
}
