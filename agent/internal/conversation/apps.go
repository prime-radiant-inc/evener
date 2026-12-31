package conversation

import (
	"regexp"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// AppsPromptSegment labels the generated prompt sandbox segment that names the
// session's HTML apps directory while the directory is bound.
const AppsPromptSegment = "HTML apps directory ($EVENER_APPS_DIR): "

// AppsSkillName is the bundled skill that guides HTML app authoring.
const AppsSkillName = "building-html-apps"

const appsCatalogLine = "- " + AppsSkillName + ": "

// appsInventoryRow matches a whole generated tools/skills inventory row
// naming one of the HTML authoring surface names, which exist only while bound.
var appsInventoryRow = regexp.MustCompile(
	`(?m)^(?:(?:added|removed) )?(?:tools|skills): (?:[^,\n]+, )*(?:display_html|debug_html|building-html-apps)(?:, [^\n]*)?(?:\n|$)`)

// ProjectAppsGuideCarrier removes the generated apps guide from a turn's
// carrier while keeping the rest of the notification intact.
// Each notification carries one guide; a tool round can carry unrelated results too.
func ProjectAppsGuideCarrier(turn *schema.Turn) {
	if turn.SkillState == nil {
		return
	}
	for _, outcome := range turn.SkillState.Outcomes {
		if outcome.Identity.Name != AppsSkillName {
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

// PromptWithoutAppsDisclosure rewrites the generated apps rows of a saved
// prompt against the restored environment; other saved instructions pass
// unchanged.
func PromptWithoutAppsDisclosure(prompt, sandboxLine string) string {
	bound := strings.Contains(sandboxLine, AppsPromptSegment)
	lines := strings.Split(prompt, "\n")
	kept := lines[:0]
	inCallableTools := false
	for _, line := range lines {
		inCallableTools = line == "Currently callable tools:" || (inCallableTools && strings.HasPrefix(line, "- `"))
		appsSandboxRow := strings.HasPrefix(line, "Sandbox: ") && strings.Contains(line, AppsPromptSegment)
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
	if prompt != "" && bound && !strings.Contains(prompt, AppsPromptSegment) {
		kept = append(kept, "Sandbox: "+sandboxLine)
	}
	return strings.Join(kept, "\n")
}

// ProjectRetainedAppsHistory removes generated disclosures from retained
// history and reports whether an environment inventory row changed.
func ProjectRetainedAppsHistory(history []schema.Turn) bool {
	changed := false
	for i := range history {
		ProjectAppsGuideCarrier(&history[i])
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
