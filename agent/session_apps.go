package agent

import (
	"log/slog"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
)

// Generated prompt fragments naming the HTML authoring surface.
const (
	appsPromptSegment = "HTML apps directory ($EVENER_APPS_DIR): "
	appsCatalogLine   = "- building-html-apps: "
)

// bindSessionApps grants the session's HTML authoring directory to an
// eligible interactive root.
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

// sessionAppsEligible reports whether this launch may bind an HTML authoring
// directory: a project session that is an interactive root.
func sessionAppsEligible(cfg SessionConfig, subagent, unattendedLaunch bool) bool {
	return cfg.Project.ID != "" && cfg.StateDir != "" &&
		interactiveRootSession(cfg, subagent) && !unattendedLaunch && !cfg.TurnEndsProcess
}

// promptWithoutAppsDisclosure drops the skill-catalog entry row and rebuilds
// the generated Sandbox row from the restored environment, or drops it when
// that renders empty; other saved instructions pass unchanged.
func promptWithoutAppsDisclosure(prompt, sandboxLine string) string {
	lines := strings.Split(prompt, "\n")
	kept := lines[:0]
	for _, line := range lines {
		appsSandboxRow := strings.HasPrefix(line, "Sandbox: ") && strings.Contains(line, appsPromptSegment)
		switch {
		case strings.HasPrefix(line, appsCatalogLine), appsSandboxRow && sandboxLine == "":
			continue
		case appsSandboxRow:
			line = "Sandbox: " + sandboxLine
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
