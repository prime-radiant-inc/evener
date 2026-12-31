package agent

import (
	"log/slog"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
)

func bindSessionApps(env execenv.ExecutionEnvironment, cfg SessionConfig, id string, subagent, unattendedLaunch bool) (execenv.ExecutionEnvironment, error) {
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return env, nil
	}
	if le.AppsDir() != "" { // pre-bound: clone unbound before the eligibility check
		le = le.WithWorkingDirectory(le.WorkingDirectory())
		if err := le.SandboxReRootError(); err != nil {
			return nil, err
		}
	}
	if !sessionAppsEligible(cfg, subagent, unattendedLaunch) {
		return le, nil
	}
	parent, err := schema.SessionDir(cfg.StateDir, id)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(cfg.StateDir, filepath.Join(parent, "apps"))
	if err != nil {
		return nil, err
	}
	if err := le.BindAppsDir(cfg.StateDir, rel); err != nil {
		slog.Warn("session HTML authoring unavailable", "session", id, "error", err)
	}
	return le, nil
}

func sessionAppsEligible(cfg SessionConfig, subagent, unattendedLaunch bool) bool {
	return cfg.Project.ID != "" && cfg.StateDir != "" &&
		interactiveRootSession(&cfg, subagent) && !unattendedLaunch && !cfg.TurnEndsProcess
}

// projectRetainedAppsHistory removes generated disclosures from retained
// history unless this session's local environment is bound to its own apps
// directory, reporting whether an inventory row changed.
func projectRetainedAppsHistory(env execenv.ExecutionEnvironment, history []schema.Turn) bool {
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok && le.AppsDir() != "" {
		return false
	}
	return conversation.ProjectRetainedAppsHistory(history)
}
