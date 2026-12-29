package agent

import (
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/schema"
)

// ScanWorkspace walks the working directory and returns structured context
// about its contents: a directory tree and build system information.
func ScanWorkspace(root string) schema.WorkspaceInfo {
	return workspace.Scan(root)
}
