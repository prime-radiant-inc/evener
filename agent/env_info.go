package agent

import (
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/schema"
)

// Serial lifecycle tests can override the per-command bound for a session
// snapshot without changing the defaults used by other workspace callers.
var gitExecTimeout = workspace.DefaultGitExecTimeout()

// ScanWorkspace walks the working directory and returns structured context
// about its contents: a directory tree and build system information.
func ScanWorkspace(root string) schema.WorkspaceInfo {
	return workspace.Scan(root)
}

// snapshotEnvironmentInfo reads the environment snapshot used by this session.
// Tests can inject the host boundary while exercising the real lifecycle.
func (s *Session) snapshotEnvironmentInfo(env execenv.ExecutionEnvironment) schema.EnvironmentInfo {
	if snapshot := s.cfg.testOnly.environmentInfo; snapshot != nil {
		return snapshot(env, s.sclock())
	}
	return workspace.SnapshotEnvironment(env, s.sclock())
}
