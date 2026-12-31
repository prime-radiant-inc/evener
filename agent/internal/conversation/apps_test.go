package conversation

import (
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func appsTurnOutcome(name, toolCallID string) schema.SkillActivationOutcome {
	return schema.SkillActivationOutcome{
		ToolCallID: toolCallID,
		Identity:   schema.SkillContentIdentity{Name: name},
	}
}

func TestProjectAppsGuideCarrier(t *testing.T) {
	t.Parallel()
	const (
		guideName   = "building-html-apps"
		otherSkill  = "other-skill"
		noticeText  = "GUIDE_NOTICE_41d2"
		guideResult = "GUIDE_RESULT_92c7"
		siblingText = "SIBLING_RESULT_7a3b"
	)
	newStored := func() *schema.TurnStored { return &schema.TurnStored{Offset: 4, Length: 9} }

	t.Run("nil skill state leaves notification unchanged", func(t *testing.T) {
		turn := schema.Turn{
			Kind:    schema.TurnSystem,
			Message: llm.UserMachinery(noticeText),
			Stored:  newStored(),
		}
		before := turn.Message
		ProjectAppsGuideCarrier(&turn)
		if !reflect.DeepEqual(turn.Message, before) || turn.Stored == nil {
			t.Fatalf("nil skill state changed turn: message=%+v stored=%v", turn.Message, turn.Stored)
		}
	})

	t.Run("unrelated identity leaves carrier unchanged", func(t *testing.T) {
		turn := schema.Turn{
			Kind:       schema.TurnSystem,
			Message:    llm.UserMachinery(noticeText),
			SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{appsTurnOutcome(otherSkill, "call-1")}},
		}
		before := turn.Message
		ProjectAppsGuideCarrier(&turn)
		if !reflect.DeepEqual(turn.Message, before) {
			t.Fatalf("unrelated outcome changed message: %+v", turn.Message)
		}
	})

	t.Run("system notification keeps only machinery framing", func(t *testing.T) {
		turn := schema.Turn{
			Kind:       schema.TurnSystem,
			Message:    llm.UserMachinery(noticeText),
			SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{appsTurnOutcome(guideName, "call-guide")}},
		}
		ProjectAppsGuideCarrier(&turn)
		if turn.Message.Text() != "" || turn.Message.Role != llm.RoleUser ||
			len(turn.Message.Content) != 1 || !turn.Message.Content[0].Machinery {
			t.Fatalf("guide notification not blanked in place: %+v", turn.Message)
		}
	})

	t.Run("tool round clears guide result and preserves sibling", func(t *testing.T) {
		guide := &llm.ToolResultData{ToolCallID: "call-guide", Content: guideResult}
		sibling := &llm.ToolResultData{ToolCallID: "call-sibling", Content: siblingText}
		turn := schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: guide},
				{Kind: llm.ContentToolResult, ToolResult: sibling},
			}},
			SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{appsTurnOutcome(guideName, "call-guide")}},
			Stored:     newStored(),
		}
		ProjectAppsGuideCarrier(&turn)
		if guide.Content != "" {
			t.Errorf("guide result content = %v, want empty", guide.Content)
		}
		if sibling.Content != siblingText {
			t.Errorf("sibling result content = %v, want %q", sibling.Content, siblingText)
		}
		if turn.Message.Role != llm.RoleTool || len(turn.Message.Content) != 2 {
			t.Errorf("tool round framing changed: %+v", turn.Message)
		}
		if turn.Stored != nil {
			t.Error("projected tool round kept a stored transcript line")
		}
	})

	t.Run("unmatched call id preserves tool round and storage", func(t *testing.T) {
		result := &llm.ToolResultData{ToolCallID: "call-other", Content: guideResult}
		turn := schema.Turn{
			Kind:       schema.TurnToolResults,
			Message:    llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: result}}},
			SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{appsTurnOutcome(guideName, "call-guide")}},
			Stored:     newStored(),
		}
		ProjectAppsGuideCarrier(&turn)
		if result.Content != guideResult || turn.Stored == nil {
			t.Fatalf("unmatched call id changed tool round: content=%v stored=%v", result.Content, turn.Stored)
		}
	})

	t.Run("empty outcome list preserves turn", func(t *testing.T) {
		result := &llm.ToolResultData{ToolCallID: "call-guide", Content: guideResult}
		turn := schema.Turn{
			Kind:       schema.TurnToolResults,
			Message:    llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: result}}},
			SkillState: &schema.SkillTurnState{},
			Stored:     newStored(),
		}
		ProjectAppsGuideCarrier(&turn)
		if result.Content != guideResult || turn.Stored == nil {
			t.Fatalf("empty outcomes changed tool round: content=%v stored=%v", result.Content, turn.Stored)
		}
	})
}

func TestPromptWithoutAppsDisclosure(t *testing.T) {
	t.Parallel()
	const operatorBullet = "\n\n- `display_html`"

	t.Run("operator bullet outside callable tools survives", func(t *testing.T) {
		launch := "SYSTEM_PROMPT_7bb1\nCurrently callable tools:\n- `display_html`"
		if got := PromptWithoutAppsDisclosure(launch+operatorBullet, ""); !strings.HasSuffix(got, operatorBullet) {
			t.Fatal("removed an operator bullet outside the tool list")
		}
	})

	t.Run("bound replaces apps sandbox row in place", func(t *testing.T) {
		prompt := strings.Join([]string{
			"INTRO_5a0c",
			"Sandbox: " + AppsPromptSegment + "/old/apps",
			"Currently callable tools:",
			"- `read_file`",
			"- `display_html`",
			"- `write_file`",
			"",
			"- building-html-apps: GUIDE_CATALOG_6e4f",
			"TAIL_9d1e",
		}, "\n")
		sandbox := "Read-only sandbox. " + AppsPromptSegment + "/new/apps"
		got := PromptWithoutAppsDisclosure(prompt, sandbox)
		if !strings.Contains(got, "Sandbox: "+sandbox) {
			t.Errorf("bound sandbox row missing replacement: %q", got)
		}
		if strings.Contains(got, "/old/apps") {
			t.Error("bound prompt kept the previous apps directory")
		}
		for _, keep := range []string{"INTRO_5a0c", "TAIL_9d1e", "GUIDE_CATALOG_6e4f", "- `read_file`", "- `display_html`", "- `write_file`"} {
			if !strings.Contains(got, keep) {
				t.Errorf("bound projection dropped %q", keep)
			}
		}
		if strings.Count(got, "\n") != strings.Count(prompt, "\n") {
			t.Error("bound sandbox replacement changed prompt framing")
		}
	})

	t.Run("unbound removes generated rows and keeps prose", func(t *testing.T) {
		prompt := strings.Join([]string{
			"INTRO_2c7a",
			"Sandbox: " + AppsPromptSegment + "/old/apps",
			"Currently callable tools:",
			"- `read_file`",
			"- `display_html`",
			"- `write_file`",
			"",
			"Operator notes:",
			"- building-html-apps: GUIDE_CATALOG_8b1c",
			"TAIL_4f6d",
		}, "\n")
		got := PromptWithoutAppsDisclosure(prompt, "")
		if strings.Contains(got, "/old/apps") || strings.Contains(got, "Sandbox: ") {
			t.Error("unbound prompt kept the apps sandbox row")
		}
		if strings.Contains(got, "GUIDE_CATALOG_8b1c") {
			t.Error("unbound prompt kept the guide catalog row")
		}
		if strings.Count(prompt, "- `display_html`") != 1 || strings.Count(got, "- `display_html`") != 0 {
			t.Errorf("unbound callable tools still name display_html: %q", got)
		}
		for _, keep := range []string{"INTRO_2c7a", "Operator notes:", "TAIL_4f6d", "- `read_file`", "- `write_file`"} {
			if !strings.Contains(got, keep) {
				t.Errorf("unbound projection dropped %q", keep)
			}
		}
	})

	t.Run("unbound keeps display_html outside callable tools", func(t *testing.T) {
		prompt := "Currently callable tools:\n- `read_file`\n\nOperator notes:\n- `display_html`\n"
		if got := PromptWithoutAppsDisclosure(prompt, ""); got != prompt {
			t.Fatalf("projection changed operator framing:\n%q\nwant\n%q", got, prompt)
		}
	})

	t.Run("unbound non-apps sandbox replaces apps row", func(t *testing.T) {
		prompt := strings.Join([]string{
			"INTRO_b3a9",
			"Sandbox: " + AppsPromptSegment + "/old/apps",
			"TAIL_c1e2",
		}, "\n")
		got := PromptWithoutAppsDisclosure(prompt, "Write-blocked sandbox.")
		if !strings.Contains(got, "Sandbox: Write-blocked sandbox.") || strings.Contains(got, "/old/apps") {
			t.Errorf("unbound sandbox row not replaced: %q", got)
		}
		if strings.Count(got, "\n") != strings.Count(prompt, "\n") {
			t.Error("sandbox replacement changed prompt framing")
		}
	})

	t.Run("bound prompt without apps segment appends sandbox", func(t *testing.T) {
		prompt := "INTRO_0d8e\nCurrently callable tools:\n- `display_html`\n"
		sandbox := AppsPromptSegment + "/bound/apps"
		got := PromptWithoutAppsDisclosure(prompt, sandbox)
		if !strings.HasPrefix(got, prompt) {
			t.Errorf("bound append rewrote existing prompt:\n%q", got)
		}
		if !strings.HasSuffix(got, "\nSandbox: "+sandbox) {
			t.Errorf("bound append missing sandbox row: %q", got)
		}
	})

	t.Run("empty prompt stays empty", func(t *testing.T) {
		if got := PromptWithoutAppsDisclosure("", AppsPromptSegment+"/bound/apps"); got != "" {
			t.Errorf("bound empty prompt = %q, want empty", got)
		}
		if got := PromptWithoutAppsDisclosure("", "Write-blocked sandbox."); got != "" {
			t.Errorf("unbound empty prompt = %q, want empty", got)
		}
	})
}

func TestProjectRetainedAppsHistory(t *testing.T) {
	t.Parallel()

	t.Run("nil and empty histories report no change", func(t *testing.T) {
		if ProjectRetainedAppsHistory(nil) {
			t.Error("nil history reported a change")
		}
		if ProjectRetainedAppsHistory([]schema.Turn{}) {
			t.Error("empty history reported a change")
		}
	})

	t.Run("clean history reports no change", func(t *testing.T) {
		history := []schema.Turn{
			{Kind: schema.TurnEnvironment, Message: llm.UserMachinery("tools: read_file, write_file\nSENTINEL_CLEAN_8c1a")},
			{Kind: schema.TurnUserInput, Message: llm.User("USER_PROSE_5b2d")},
		}
		before := []schema.Turn{history[0], history[1]}
		if ProjectRetainedAppsHistory(history) {
			t.Fatal("clean history reported a change")
		}
		if !reflect.DeepEqual(history, before) {
			t.Fatalf("clean history changed:\n%+v\nwant\n%+v", history, before)
		}
	})

	t.Run("inventory rows removed report exact change", func(t *testing.T) {
		envText := strings.Join([]string{
			"BASE_3f1",
			"added tools: read_file, display_html, ROW_REMOVED_TOOLS",
			"removed skills: building-html-apps, ROW_REMOVED_SKILLS",
			"skills: debug_html",
			"tools: read_file, write_file, KEEP_TOOLS_7a1",
			"tools: display_html_extra",
			"Keep prose line SENTINEL_KEEP_9d2",
		}, "\n")
		history := []schema.Turn{
			{Kind: schema.TurnEnvironment, Message: llm.User(envText)},
			{Kind: schema.TurnUserInput, Message: llm.User("USER_PROSE_6e3")},
		}
		if !ProjectRetainedAppsHistory(history) {
			t.Fatal("environment inventory rows reported no change")
		}
		env := history[0].Message
		if env.Role != llm.RoleUser || !env.Content[0].Machinery {
			t.Fatalf("projected environment message framing changed: %+v", env)
		}
		got := env.Text()
		for _, removed := range []string{"ROW_REMOVED_TOOLS", "ROW_REMOVED_SKILLS", "skills: debug_html"} {
			if strings.Contains(got, removed) {
				t.Errorf("projected environment kept %q", removed)
			}
		}
		for _, keep := range []string{"BASE_3f1", "KEEP_TOOLS_7a1", "display_html_extra", "SENTINEL_KEEP_9d2"} {
			if !strings.Contains(got, keep) {
				t.Errorf("projected environment dropped %q", keep)
			}
		}
		if history[1].Message.Text() != "USER_PROSE_6e3" {
			t.Fatal("projection changed an unrelated user turn")
		}
		if ProjectRetainedAppsHistory(history) {
			t.Fatal("already projected history reported another change")
		}
	})

	t.Run("guide carrier projection does not signal inventory change", func(t *testing.T) {
		history := []schema.Turn{{
			Kind:       schema.TurnSystem,
			Message:    llm.UserMachinery("GUIDE_NOTICE_3a8d"),
			SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{appsTurnOutcome("building-html-apps", "call-guide")}},
		}}
		if ProjectRetainedAppsHistory(history) {
			t.Fatal("guide carrier alone reported an inventory change")
		}
		if history[0].Message.Text() != "" || history[0].Message.Role != llm.RoleUser || !history[0].Message.Content[0].Machinery {
			t.Fatalf("guide carrier was not projected: %+v", history[0].Message)
		}
	})

	t.Run("tool result carrier and inventory projection combine", func(t *testing.T) {
		result := &llm.ToolResultData{ToolCallID: "call-guide", Content: "GUIDE_RESULT_4b7e"}
		history := []schema.Turn{
			{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: result}}}, SkillState: &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{appsTurnOutcome("building-html-apps", "call-guide")}}},
			{Kind: schema.TurnEnvironment, Message: llm.UserMachinery("BASE_7c4\nadded tools: display_html, ROW_REMOVED_1f6")},
		}
		if !ProjectRetainedAppsHistory(history) {
			t.Fatal("combined projection reported no inventory change")
		}
		if result.Content != "" {
			t.Errorf("tool result carrier content = %v, want empty", result.Content)
		}
		if strings.Contains(history[1].Message.Text(), "ROW_REMOVED_1f6") {
			t.Error("combined projection kept the environment removal row")
		}
	})
}
