package agent

import (
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

const (
	appsPromptSegment = "HTML apps directory ($EVENER_APPS_DIR): "
	appsSkillName     = "building-html-apps"
	appsCatalogLine   = "- " + appsSkillName + ": "
)

// appsInventoryRow matches a whole generated tools/skills inventory row
// naming one of the HTML authoring surface names, which exist only while bound.
var appsInventoryRow = regexp.MustCompile(
	`(?m)^(?:(?:added|removed) )?(?:tools|skills): (?:[^,\n]+, )*(?:display_html|debug_html|building-html-apps)(?:, [^\n]*)?(?:\n|$)`)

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

// Each notification carries one guide; a tool round can carry unrelated results too.
func projectAppsGuideCarrier(turn *schema.Turn) {
	if turn.SkillState == nil {
		return
	}
	for _, outcome := range turn.SkillState.Outcomes {
		if outcome.Identity.Name != appsSkillName {
			continue
		}
		if turn.Kind == schema.TurnSystem {
			turn.Message = llm.UserMachinery("")
			return
		}
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == outcome.ToolCallID {
				part.ToolResult.Content = ""
				turn.Stored = nil // Hydrating the original transcript line would restore the guide.
			}
		}
	}
}

// promptWithoutAppsDisclosure rewrites the generated apps rows of a saved prompt
// against the restored environment; other saved instructions pass unchanged.
func promptWithoutAppsDisclosure(prompt, sandboxLine string) string {
	bound := strings.Contains(sandboxLine, appsPromptSegment)
	lines := strings.Split(prompt, "\n")
	kept := lines[:0]
	inCallableTools := false
	for _, line := range lines {
		inCallableTools = line == "Currently callable tools:" || (inCallableTools && strings.HasPrefix(line, "- `"))
		appsSandboxRow := strings.HasPrefix(line, "Sandbox: ") && strings.Contains(line, appsPromptSegment)
		switch {
		case !bound && inCallableTools && line == "- `display_html`":
			continue
		case strings.HasPrefix(line, appsCatalogLine) && !bound, appsSandboxRow && sandboxLine == "":
			continue
		case appsSandboxRow:
			line = "Sandbox: " + sandboxLine
		}
		kept = append(kept, line)
	}
	if prompt != "" && bound && !strings.Contains(prompt, appsPromptSegment) {
		kept = append(kept, "Sandbox: "+sandboxLine)
	}
	return strings.Join(kept, "\n")
}

// projectRetainedAppsHistory removes generated disclosures and reports inventory changes.
func projectRetainedAppsHistory(env execenv.ExecutionEnvironment, history []schema.Turn) bool {
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok && le.AppsDir() != "" {
		return false
	}
	changed := false
	for i := range history {
		projectAppsGuideCarrier(&history[i])
		if history[i].Kind != schema.TurnEnvironment {
			continue
		}
		text := appsInventoryRow.ReplaceAllString(history[i].Message.Text(), "")
		if text == history[i].Message.Text() {
			continue
		}
		changed = true
		history[i].Message = llm.UserMachinery(text)
	}
	return changed
}
