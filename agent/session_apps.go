package agent

import (
	"log/slog"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
)

func bindSessionApps(env execenv.ExecutionEnvironment, cfg SessionConfig, id string) (execenv.ExecutionEnvironment, error) {
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok || cfg.Project.ID == "" || cfg.StateDir == "" {
		return env, nil
	}
	parent, err := schema.SessionDir(cfg.StateDir, id)
	if err != nil {
		return nil, err
	}
	if le.AppsDir() != "" {
		le = le.WithWorkingDirectory(le.WorkingDirectory())
		if err := le.SandboxReRootError(); err != nil {
			return nil, err
		}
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
