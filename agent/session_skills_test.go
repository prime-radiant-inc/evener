package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// useSkillCall builds a tool call to the use_skill tool.
func useSkillCall(id, skillName string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]string{"skill_name": skillName})
	return llm.ToolCallData{
		ID:        id,
		Name:      "use_skill",
		Arguments: args,
		Type:      "function",
	}
}

func TestBuildPromptDataHasUseSkillTracksCallableDefinitions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		keep   []string
		legacy bool
		want   bool
	}{
		{name: "legacy uninitialized cache", legacy: true},
		{name: "empty final cache"},
		{name: "restricted final cache", keep: []string{"read_file"}},
		{name: "callable final cache", keep: []string{"use_skill"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSession(t)
			if tc.legacy {
				// A pre-cache/legacy session has no final definitions. This is the
				// only direct assignment here; the other cases exercise the real
				// registry restriction and rebuildToolDefsCache lifecycle below.
				s.toolAdvert = s.toolAdvert.Cleared()
			} else {
				rebuildPromptToolCacheForTest(s, tc.keep...)
			}
			data, _ := s.buildPromptData(s.currentEnv())
			if got := data.HasUseSkill; got != tc.want {
				t.Fatalf("HasUseSkill = %v, want %v", got, tc.want)
			}
		})
	}
}

// rebuildPromptToolCacheForTest models the production final-tool restriction
// boundary: restrict the initialized registry, then rebuild the cached provider
// definitions that are sent to the model. HasUseSkill must follow this cache,
// not the profile's larger initial definition set.
func rebuildPromptToolCacheForTest(s *Session, keep ...string) {
	allowed := make(map[string]bool, len(keep))
	for _, name := range keep {
		allowed[name] = true
	}
	for name := range s.reg.RegisteredNames() {
		if !allowed[name] {
			s.reg.Remove(name)
		}
	}
	s.rebuildToolDefsCache()
}

func newUseSkillSession(t *testing.T, root, name string) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(useSkillCall("s1", name))
	}, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("c1", "done"))
	})
	client := llm.NewClient()
	client.Register(adapter)
	sess := newSession(t, withClient(client), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	return sess, adapter
}

func TestUseSkill_ReturnsBody(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nGreet people warmly.\n")

	sess, f := newUseSkillSession(t, root, "greet")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "greet Jesse", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// Verify the use_skill tool result was returned in the conversation.
	// The fakeAdapter captures requests; the second request should include
	// a tool result containing the skill body.
	reqs := f.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(reqs))
	}

	// Look for "Greet people warmly" in the second request's messages (tool result).
	found := false
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult {
				content, _ := part.ToolResult.Content.(string)
				if strings.Contains(content, "Greet people warmly") {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("expected skill body 'Greet people warmly' in tool result of second request")
	}
}

func TestUseSkill_InlineMentionPreservesUserInput(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nGreet people warmly.\n")

	input := "Please use /greet for Jesse"
	skillBody := "Greet people warmly."
	sess, adapter := newUseSkillSession(t, root, "greet")
	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	eventsSeen := collect()

	var userInputs []string
	for _, ev := range eventsSeen {
		if ev.Kind != events.EventUserInput {
			continue
		}
		data, ok := ev.Data.(events.UserInputData)
		if ok {
			userInputs = append(userInputs, data.Text)
		}
	}
	if len(userInputs) != 1 || userInputs[0] != input {
		t.Fatalf("user input events = %q, want complete sentence %q", userInputs, input)
	}
	if strings.Contains(userInputs[0], "Greet people warmly.") {
		t.Fatal("inline mention expanded the skill body before the model turn")
	}

	requests := adapter.Requests()
	if len(requests) < 2 {
		t.Fatalf("expected tool follow-up request, got %d requests", len(requests))
	}
	requestUserTexts := userMessageTexts(requests[0])
	if len(requestUserTexts) == 0 || requestUserTexts[len(requestUserTexts)-1] != input {
		t.Fatalf("provider user messages = %q, want final message exactly %q", requestUserTexts, input)
	}
	if strings.Contains(requestUserTexts[len(requestUserTexts)-1], skillBody) {
		t.Fatal("provider request expanded the inline skill body before the model turn")
	}

	foundSkillBody := false
	for _, msg := range requests[1].Messages {
		for _, part := range msg.Content {
			if part.Kind != llm.ContentToolResult {
				continue
			}
			content, _ := part.ToolResult.Content.(string)
			if strings.Contains(content, "Greet people warmly.") {
				foundSkillBody = true
			}
		}
	}
	if !foundSkillBody {
		t.Fatal("scripted inline use_skill call did not return the skill body")
	}
}

func TestStandaloneSkillActivationUsesCanonicalPluginName(t *testing.T) {
	s := newTestSession(t)
	s.skills.SetDiscovery(skill.Catalog{Entries: map[string]skill.Descriptor{
		"plugin:simplify": {CatalogName: "plugin:simplify", Controls: skill.InvocationControls{UserInvocable: true}, Meta: skill.SkillMeta{Name: "simplify", SkillFile: writeSkillBodyFile(t, "plugin steps")}},
	}}, nil)
	_ = drainSlashEvents(s)

	got := s.expandSlashCommand(context.Background(), "/plugin:simplify")
	if !got.Handled || got.Text != "/plugin:simplify" {
		t.Fatalf("expanded = %+v; want handled with the original input preserved", got)
	}
	// The activation event belongs to final dispatch admission; expansion
	// itself prepares the batch under the canonical plugin name.
	if got.Activations == nil || len(got.Activations.Items) != 1 {
		t.Fatalf("activations = %+v, want one prepared item", got.Activations)
	}
	item := got.Activations.Items[0]
	if item.Invocation.Name != "plugin:simplify" || item.Loaded.Body != "plugin steps" {
		t.Fatalf("prepared = %q/%q, want plugin:simplify with its body", item.Invocation.Name, item.Loaded.Body)
	}
	for _, ev := range drainSlashEvents(s) {
		if ev.Kind == events.EventSkillActivated {
			t.Fatal("expansion emitted a premature skill activation")
		}
	}
}

func TestUseSkill_NotFound_ReturnsError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	// No skills directory — use_skill("nonexistent") should return error.

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "anthropic"})

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	defer sess.Close()

	res := sess.reg.ExecuteCall(context.Background(), sess.env, useSkillCall("s1", "nonexistent"))
	if !res.IsError {
		t.Fatalf("expected error for unknown skill, got: %s", res.Output)
	}
	if !strings.Contains(res.Output, "nonexistent") {
		t.Fatalf("error should mention skill name, got: %s", res.Output)
	}
}

func TestUseSkill_EmitsEvent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "deploy", "---\nname: deploy\ndescription: \"Deploy skill\"\n---\nDeploy instructions.\n")

	sess, _ := newUseSkillSession(t, root, "deploy")
	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "deploy", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	var skillEvents []events.SessionEvent
	for _, ev := range evs {
		if ev.Kind == events.EventSkillActivated {
			skillEvents = append(skillEvents, ev)
		}
	}
	if len(skillEvents) != 1 {
		t.Fatalf("expected 1 SKILL_ACTIVATED event, got %d", len(skillEvents))
	}
	if d, ok := skillEvents[0].Data.(events.SkillActivatedData); !ok || d.Name != "deploy" {
		t.Fatalf("event name: got %+v want name %q", skillEvents[0].Data, "deploy")
	}
}

func TestUseSkill_SystemPromptContainsSkillList(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nBody.\n")

	sess := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(newAnthropicProfile("claude-test")), withDir(root))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool {
		return s.CatalogNameOrName() == "greet" && s.Description == "Greeting skill"
	}) {
		t.Fatalf("prompt skills = %+v, want greet with its description", data.Skills)
	}
}

func TestOpenAI_SkillsSectionUsesUseSkill(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nBody.\n")

	sess := newSession(t, withDir(root))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !data.HasUseSkill {
		t.Fatal("HasUseSkill = false, want true on the openai surface")
	}
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool {
		return s.CatalogNameOrName() == "greet" && s.Description == "Greeting skill" &&
			strings.HasSuffix(s.SkillFile, filepath.Join("skills", "greet", "SKILL.md"))
	}) {
		t.Fatalf("prompt skills = %+v, want greet with its description and skill directory", data.Skills)
	}
}

func TestOpenAI_PluginSkillCatalogUsesNamespacedName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	pluginDir := makePluginDir(t, "skill-plugin")
	skillDir := filepath.Join(pluginDir, "skills", "my-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: my-skill\ndescription: \"Plugin skill\"\n---\nBody.\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sess := newSession(t, withDir(root), withConfig(SessionConfig{
		PluginDirs:    []string{pluginDir},
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool { return s.CatalogNameOrName() == "skill-plugin:my-skill" }) {
		t.Fatalf("prompt skills = %+v, want the namespaced skill-plugin:my-skill", data.Skills)
	}
	if slices.ContainsFunc(data.Skills, func(s skillEntry) bool { return s.CatalogNameOrName() == "my-skill" }) {
		t.Fatalf("prompt skills = %+v, advertised the bare plugin skill name", data.Skills)
	}
	// The catalog must render the namespaced name: it is the key use_skill loads.
	prompt, warning, _ := sess.renderSystemPrompt(sess.currentEnv())
	if warning != "" {
		t.Fatalf("renderSystemPrompt warning: %s", warning)
	}
	if !strings.Contains(prompt, "skill-plugin:my-skill") {
		t.Fatal("rendered prompt lacks the namespaced catalog name skill-plugin:my-skill")
	}
}

func TestOpenAI_IncludesUseSkillTool(t *testing.T) {
	t.Parallel()
	p := NewOpenAIProfile("gpt-5.2")
	for _, td := range p.ToolDefinitions() {
		if td.Name == "use_skill" {
			return
		}
	}
	t.Fatal("OpenAI profile should include use_skill tool definition")
}

func TestOpenAIUseSkillToolExecutes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nUse greeting style.\n")

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(root), withConfig(SessionConfig{}))
	defer sess.Close()

	tool := sess.reg.Get("use_skill")
	if tool == nil {
		t.Fatal("OpenAI session registry missing use_skill executor")
	}

	result := sess.reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(root), llm.ToolCallData{
		ID:        "call_use_skill",
		Name:      "use_skill",
		Arguments: json.RawMessage(`{"skill_name":"greet","intent":"test skill loading"}`),
		Type:      "function",
	})
	if result.IsError {
		t.Fatalf("use_skill returned error: %s", result.Output)
	}
	if !strings.Contains(result.Output, "Use greeting style.") {
		t.Fatalf("use_skill output missing skill body: %q", result.Output)
	}
}

// discoverProjectSkills returns the available skills Discover finds for env and
// extraDirs outside the bundled set, keyed by catalog name.
func discoverProjectSkills(t *testing.T, env execenv.ExecutionEnvironment, extraDirs ...string) map[string]skill.SkillMeta {
	t.Helper()
	out := map[string]skill.SkillMeta{}
	for name, d := range skill.Discover(env, skill.DiscoverOptions{ExtraDirs: extraDirs}).Entries {
		if d.Unavailable || d.Bundled {
			continue
		}
		out[name] = d.Meta
	}
	return out
}

func TestDiscover_NonGitDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	writeSkillMD(t, root, "greet", "---\nname: greet\ndescription: \"Greeting skill\"\n---\nBody.\n")

	// Verify discovery actually works at the filesystem level — the session
	// field test is in TestUseSkill_SystemPromptContainsSkillList above.
	// Also verify that a non-git directory (skill dir created manually) still works.
	nonGit := t.TempDir()
	writeSkillMD(t, nonGit, "manual", "---\nname: manual\ndescription: \"Manual skill\"\n---\nManual.\n")

	env := execenv.NewLocalExecutionEnvironment(nonGit)
	skills := discoverProjectSkills(t, env)
	if _, ok := skills["manual"]; !ok {
		t.Errorf("expected skill 'manual' discovered in non-git directory")
	}
}

func TestNewSessionAutomaticallyDiscoversUserSkill(t *testing.T) {
	user, project := newUserSkillProject(t)

	const body = "automatic user skill sentinel"
	writeSkillMD(t, user, "automatic-user", "---\nname: automatic-user\ndescription: automatic user skill\n---\n"+body+"\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{})

	if _, ok := sess.skills.Catalog().Entries["automatic-user"]; !ok {
		t.Fatal("automatic user skill was not discovered")
	}
	got := sess.expandSlashCommand(context.Background(), "/automatic-user")
	if !got.Handled || got.Activations == nil || len(got.Activations.Items) != 1 || !strings.Contains(got.Activations.Items[0].Loaded.Body, body) {
		t.Fatalf("slash skill expansion = %+v; want a handled activation with body %q", got, body)
	}
}

// TestNoUserSkillsEnvHidesUserAndPluginSkills pins the hermetic switch the
// tool-fluency harness sets: EVENER_NO_USER_SKILLS=1 drops the operator's home
// skills (~/.agents/skills), their user config skills, and installed plugins'
// skills, while bundled and project skills remain. Without it an eval round's
// catalog would depend on who runs it (#3227).
func TestNoUserSkillsEnvHidesUserAndPluginSkills(t *testing.T) {
	user, project := newUserSkillProject(t)
	t.Setenv(envvars.EVENERNoUserSkills.Name, "1")

	writeSkillMD(t, filepath.Join(os.Getenv("HOME"), ".agents"), "home-skill", "---\nname: home-skill\ndescription: home\n---\nHOME_BODY\n")
	writeSkillMD(t, user, "user-skill", "---\nname: user-skill\ndescription: user\n---\nUSER_BODY\n")
	writeSkillMD(t, project, "project-skill", "---\nname: project-skill\ndescription: project\n---\nPROJECT_BODY\n")

	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("MkdirAll plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(`{"name":"probe"}`), 0o644); err != nil {
		t.Fatalf("WriteFile plugin manifest: %v", err)
	}
	writeSkillMD(t, pluginDir, "plugin-skill", "---\nname: plugin-skill\ndescription: plugin\n---\nPLUGIN_BODY\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{PluginDirs: []string{pluginDir}})

	for _, hidden := range []string{"home-skill", "user-skill", "probe:plugin-skill"} {
		if _, ok := sess.skills.Catalog().Entries[hidden]; ok {
			t.Errorf("skill %q was discovered despite %s=1", hidden, envvars.EVENERNoUserSkills.Name)
		}
	}
	if _, ok := sess.skills.Catalog().Entries["project-skill"]; !ok {
		t.Error("project skill must remain discoverable")
	}
}

func TestConfiguredSkillDirShadowsAutomaticUserSkill(t *testing.T) {
	user, project := newUserSkillProject(t)

	writeSkillMD(t, user, "same-name", "---\nname: same-name\ndescription: user\n---\nuser body\n")

	extraDir := t.TempDir()
	writeSkillDirect(t, extraDir, "same-name", "---\nname: same-name\ndescription: configured\n---\nconfigured body\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{SkillsDirs: []string{extraDir}})

	if got := sess.skills.Catalog().Entries["same-name"].Meta.Description; got != "configured" {
		t.Fatalf("skill description = %q, want configured", got)
	}
}

func TestProjectSkillShadowsAutomaticUserSkill(t *testing.T) {
	user, project := newUserSkillProject(t)
	writeSkillMD(t, project, "same-name", "---\nname: same-name\ndescription: project\n---\nproject body\n")

	writeSkillMD(t, user, "same-name", "---\nname: same-name\ndescription: user\n---\nuser body\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{})

	if got := sess.skills.Catalog().Entries["same-name"].Meta.Description; got != "project" {
		t.Fatalf("skill description = %q, want project", got)
	}
}

func TestSkillCatalogPortableFilteredStartup(t *testing.T) {
	isolateSkillHomes(t)
	home, root := os.Getenv("HOME"), t.TempDir()
	for _, f := range []struct{ name, controls string }{{"portable-both", ""}, {"portable-user", "disable-model-invocation: true\n"}, {"portable-model", "user-invocable: false\n"}, {"portable-invalid", "user-invocable: \"true\"\n"}} {
		writeSkillMD(t, filepath.Join(home, ".agents"), f.name, "---\nname: "+f.name+"\ndescription: fixture\n"+f.controls+"---\nPORTABLE_SESSION_1\n")
	}
	sess := newSkillDiscoverySession(t, root, SessionConfig{})
	for _, fallback := range []bool{false, true} {
		if fallback {
			rebuildPromptToolCacheForTest(sess, "read_file")
		}
		got := map[string]bool{}
		data, _ := sess.buildPromptData(sess.currentEnv())
		for _, d := range data.Skills {
			got[d.CatalogName] = true
		}
		if !got["portable-both"] || !got["portable-model"] || got["portable-user"] || got["portable-invalid"] {
			t.Fatalf("model fallback=%v entries=%v", fallback, got)
		}
	}
	got := map[string]bool{}
	for _, d := range sess.DetailedStatus().Skills {
		got[d.Name] = true
		if d.SkillFile != "" || d.Dir != "" {
			t.Fatalf("completion leaked path: %+v", d)
		}
	}
	if !got["portable-both"] || !got["portable-user"] || got["portable-model"] || got["portable-invalid"] {
		t.Fatalf("user entries=%v", got)
	}
}

func TestSkillCatalogInspectionCopiesFullMetadata(t *testing.T) {
	isolateSkillHomes(t)
	root, plug := skillFixtureRoot(t), makePluginDir(t, "inspect")
	for _, f := range []struct{ name, controls string }{{"hidden", "disable-model-invocation: true\nuser-invocable: false\n"}, {"invalid", "user-invocable: \"true\"\n"}} {
		writeSkillMD(t, plug, f.name, "---\nname: "+f.name+"\ndescription: fixture\nallowed-tools: [read_file]\nmetadata:\n  nested: [ORIGINAL_1]\n"+f.controls+"---\nINSPECT_1\n")
	}
	sess := newSkillDiscoverySession(t, root, SessionConfig{PluginDirs: []string{plug}})
	status := sess.DetailedStatus()
	seen := map[string]skill.Descriptor{}
	previous := ""
	for _, d := range status.SkillCatalog {
		if d.CatalogName <= previous {
			t.Fatalf("unsorted catalog: %+v", status.SkillCatalog)
		}
		previous = d.CatalogName
		if d.Meta.Dir != "" || d.Meta.SkillFile != "" {
			t.Fatalf("inspection leaked paths: %+v", d)
		}
		seen[d.CatalogName] = d
	}
	hidden, ok := seen["inspect:hidden"]
	if !ok || hidden.Meta.Name != "hidden" || !hidden.Controls.DisableModelInvocation || hidden.Controls.UserInvocable || hidden.Unavailable {
		t.Fatalf("hidden=%+v", hidden)
	}
	invalid, ok := seen["inspect:invalid"]
	if !ok || !invalid.Unavailable {
		t.Fatalf("invalid=%+v", invalid)
	}
	for _, d := range status.Skills {
		if d.Name == "inspect:hidden" || d.Name == "inspect:invalid" {
			t.Fatalf("completion leaked %+v", d)
		}
	}
	found := false
	for i, d := range status.SkillDiagnostics {
		if d.Category == "invalid_control" && d.Name == "inspect:invalid" && d.Source == filepath.Join(plug, "skills", "invalid", "SKILL.md") {
			found = true
		}
		status.SkillDiagnostics[i].Source = "MUTATED_1"
	}
	if !found {
		t.Fatalf("diagnostic=%+v", status.SkillDiagnostics)
	}
	hidden.Meta.AllowedTools[0] = "MUTATED_1"
	hidden.Meta.Metadata["metadata"].(map[string]any)["nested"].([]any)[0] = "MUTATED_1"
	live := sess.skills.Catalog().Entries["inspect:hidden"]
	if live.Meta.AllowedTools[0] != "read_file" || live.Meta.Metadata["metadata"].(map[string]any)["nested"].([]any)[0] != "ORIGINAL_1" {
		t.Fatalf("inspection aliased live metadata: %+v", live)
	}
	for _, d := range sess.skills.Catalog().Diagnostics {
		if d.Source == "MUTATED_1" {
			t.Fatal("inspection aliased live diagnostics")
		}
	}
}

func TestSkillCatalogStatusCopiesNonStringKeyMetadata(t *testing.T) {
	isolateSkillHomes(t)
	root := t.TempDir()
	writeSkillMD(t, root, "numeric", "---\nname: numeric\ndescription: fixture\nmetadata:\n  1:\n    - ORIGINAL\n    - true: [ORIGINAL]\n---\nBODY\n")
	sess := newSkillDiscoverySession(t, root, SessionConfig{})
	descriptor, err := sess.skills.Catalog().ResolveExact("numeric")
	if err != nil || descriptor.Unavailable {
		t.Fatalf("parsed descriptor=%+v err=%v", descriptor, err)
	}
	want := map[any]any{1: []any{"ORIGINAL", map[any]any{true: []any{"ORIGINAL"}}}}
	if got := descriptor.Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("discovered metadata=%#v want=%#v", got, want)
	}
	var inspection skill.Descriptor
	for _, d := range sess.DetailedStatus().SkillCatalog {
		if d.CatalogName == "numeric" {
			inspection = d
		}
	}
	if got := inspection.Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("status metadata=%#v want=%#v", got, want)
	}
	nested := inspection.Meta.Metadata["metadata"].(map[any]any)
	nested[2] = "MUTATED"
	nested[1].([]any)[0] = "MUTATED"
	nested[1].([]any)[1].(map[any]any)[true].([]any)[0] = "MUTATED"
	if got := sess.skills.Catalog().Entries["numeric"].Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("status mutation changed live metadata=%#v want=%#v", got, want)
	}
}

// A relative HOME names no home directory, so session startup scans no home
// skills rather than a .agents directory under the working directory.
func TestNewSessionScansNoHomeSkillsForARelativeHOME(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv("HOME", "relative-home")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	markGitRoot(t, project)
	writeSkillMD(t, filepath.Join(cwd, "relative-home", ".agents"), "cwd-home-skill", "---\nname: cwd-home-skill\ndescription: cwd\n---\nCWD_BODY\n")

	sess := newSkillDiscoverySession(t, project, SessionConfig{})

	if _, ok := sess.skills.Catalog().Entries["cwd-home-skill"]; ok {
		t.Fatal("session discovered a home skill under the working directory")
	}
}

// The following tests pin that a role preload reaches a child only when the
// child's own skillAvailableToSession accepts it. The preload is prepared on the
// creating parent, and a frozen descriptor replays the body frozen at creation,
// so construction is the first point either path can ask the receiving session.
// Fixture bodies are opaque sentinels; assertions read the typed skill-context
// document and the structured lifecycle inventory, never prose.

const (
	followablePreloadName     = "opaque-preload"
	secondPreloadName         = "opaque-second-preload"
	gardeningPreloadSentinel  = "GARDENING_PRELOAD_SENTINEL_4455"
	followablePreloadSentinel = "FOLLOWABLE_PRELOAD_SENTINEL_4455"
	secondPreloadSentinel     = "SECOND_PRELOAD_SENTINEL_4455"
)

// renderedPreloadFixture builds the exact rendered document a role preload
// freezes: the typed skill-context envelope wrapping an opaque body.
func renderedPreloadFixture(name, body string) string {
	return skill.Render(skill.LoadedSkill{
		Descriptor: skill.Descriptor{
			CatalogName: name,
			Meta: skill.SkillMeta{
				Name:        name,
				Description: "fixture " + name,
				SkillFile:   "/fixture/" + name + "/SKILL.md",
				Dir:         "/fixture/" + name,
			},
		},
		Body: body,
	}).Content
}

func preloadMetadataFixture(name string) schema.FrozenSkillPreload {
	return schema.FrozenSkillPreload{
		Name:           name,
		Description:    "fixture " + name,
		Source:         "/fixture/" + name + "/SKILL.md",
		FileDigest:     "file-" + name,
		RenderedDigest: "rendered-" + name,
	}
}

// preloadTestConfig binds a real memory state root so a root session in these
// tests can save memory, which is the premise the role preload must pass on the
// creating parent before the child's own capability is checked.
func preloadTestConfig(t *testing.T) SessionConfig {
	t.Helper()
	return SessionConfig{
		StateDir:         t.TempDir(),
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "fixture-project",
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
}

func writePreloadSkill(t *testing.T, root, name, sentinel string) {
	t.Helper()
	writeSkillMD(t, root, name, "---\nname: "+name+"\ndescription: fixture\n---\n"+sentinel+"\n")
}

// requirePreloadEnvelopes asserts the provider request carries exactly the
// named typed skill-context documents, by canonical name.
func requirePreloadEnvelopes(t *testing.T, req llm.Request, want ...string) {
	t.Helper()
	var got []string
	for _, envelope := range requestSkillEnvelopes(t, req) {
		got = append(got, envelope.Doc.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("delivered skill envelopes = %v, want %v", got, want)
	}
}

// requirePreloadRecords asserts the lifecycle inventory's preload half names
// exactly want and no other preload is present.
func requirePreloadRecords(t *testing.T, s *Session, want ...string) {
	t.Helper()
	var got []string
	for name, entry := range lifecycleInventory(s) {
		if entry.Preload != nil {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("inventory preload records = %v, want %v", got, want)
	}
}

// A save-capable root prepares a gardening-memory role preload on itself, so
// the parent gate passes. The child delegate never has the save tools (#4190),
// so the preload must not reach it; the followable preload beside it must.
func TestRolePreloadDropsUnfollowableSkillForIncapableDelegate(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	markGitRoot(t, root)
	writePreloadSkill(t, root, followablePreloadName, followablePreloadSentinel)
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}}
	s := newSession(t, withAdapter(adapter), withDir(root),
		withProfile(newAnthropicProfile("claude-test")),
		withConfig(preloadTestConfig(t)))
	if !s.memorySaveInstructionsEnabled() {
		t.Fatal("fixture parent must be able to save memory, or the role preload never passes the parent gate")
	}
	s.plugins.agents["preload-role"] = plugin.Agent{
		Name: "preload-role", PluginName: "test", AllTools: true,
		SystemPrompt: "preload role",
		Skills:       []string{gardeningMemorySkillName, followablePreloadName},
	}
	sub := s.getSub(spawnRuntimeAgent(t, s, delegateArgs{Task: "child task", AgentType: "preload-role"}))
	if sub == nil {
		t.Fatalf("spawned subagent is not tracked")
	}
	select {
	case <-sub.done:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the preload child")
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want exactly the child's one request", len(requests))
	}
	if sub.sess.skillAvailableToSession(gardeningMemorySkillName) {
		t.Fatal("fixture delegate unexpectedly can save memory")
	}
	requirePreloadEnvelopes(t, requests[0], followablePreloadName)
	requirePreloadRecords(t, sub.sess, followablePreloadName)
}

// A delegate created before this fix can have a gardening-memory preload record
// in its persisted SessionMeta.Skills. Restoring it through the exact
// delegateRuntime.restoreIdle path must drop both the body and the preload
// record, while an ordinary activation record for the same name stays as the
// retained-but-unavailable record #4458 established.
func TestRestoredDelegateDropsUnfollowablePreloadRecord(t *testing.T) {
	t.Parallel()
	gardenMetadata := preloadMetadataFixture(gardeningMemorySkillName)
	followableMetadata := preloadMetadataFixture(followablePreloadName)
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.FrozenSkillNames = []string{gardeningMemorySkillName, followablePreloadName}
		descriptor.FrozenSkillBodies = []string{
			renderedPreloadFixture(gardeningMemorySkillName, gardeningPreloadSentinel),
			renderedPreloadFixture(followablePreloadName, followablePreloadSentinel),
		}
		descriptor.FrozenSkillMetadata = []schema.FrozenSkillPreload{gardenMetadata, followableMetadata}
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("done-1", "ok")) },
	})
	ordinary := schema.OrdinarySkillActivation{
		Identity: schema.SkillContentIdentity{
			Name:           gardeningMemorySkillName,
			DeclaredName:   gardeningMemorySkillName,
			Source:         gardenMetadata.Source,
			FileDigest:     gardenMetadata.FileDigest,
			RenderedDigest: gardenMetadata.RenderedDigest,
		},
		Description:  gardenMetadata.Description,
		Route:        "user_selection",
		InvocationID: "skill-op-1",
	}
	childMeta, err := schema.LoadSessionMeta(fixture.stateDir, fixture.childID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	childMeta.Skills = &schema.SkillLifecycleSnapshot{
		Revision: 7,
		Inventory: map[string]schema.SkillInventoryEntry{
			gardeningMemorySkillName: {Preload: &gardenMetadata, Ordinary: &ordinary},
			followablePreloadName:    {Preload: &followableMetadata},
		},
	}
	if err := schema.SaveSessionMeta(fixture.stateDir, childMeta); err != nil {
		t.Fatalf("SaveSessionMeta(child): %v", err)
	}
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	// The restored child's construction reads this test config from the parent.
	root.cfg.testOnly.minimalSystemPrompt = false
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("cold idle delegate was reported retained")
	}
	defer sub.sess.discardRestoredCandidate()
	if sub.sess.skillAvailableToSession(gardeningMemorySkillName) {
		t.Fatal("restored delegate unexpectedly can save memory")
	}
	if _, err := sub.sess.ProcessInput(context.Background(), "restored task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := fixture.adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	requirePreloadEnvelopes(t, requests[0], followablePreloadName)
	requirePreloadRecords(t, sub.sess, followablePreloadName)
	inventory := lifecycleInventory(sub.sess)
	entry, ok := inventory[gardeningMemorySkillName]
	if !ok || entry.Ordinary == nil {
		t.Fatalf("ordinary activation record for %s was not preserved: %+v", gardeningMemorySkillName, entry)
	}
	if entry.Preload != nil {
		t.Fatalf("restored inventory kept the unfollowable preload record: %+v", entry.Preload)
	}
	if inventory[followablePreloadName].Preload == nil {
		t.Fatalf("followable preload record was not preserved: %+v", inventory[followablePreloadName])
	}
}

// A restored inventory record can outlive the spawn carrier that delivered it.
// Construction prunes it by the same capability answer even when no carrier
// names it, so the durable record cannot claim a permanent body this session
// does not have.
func TestRestoredInventoryPreloadPrunedWithoutCarrier(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := NewOpenAIProfile("gpt-5.2")
	parentID := identifier.MustNewSessionID()
	childID := identifier.MustNewSessionID()
	gardenMetadata := preloadMetadataFixture(gardeningMemorySkillName)
	meta := schema.SessionMeta{
		ID:              childID,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
		ParentSessionID: parentID,
		Config:          SessionConfig{MaxSubagentDepth: 1}.toSnapshot(),
		Skills: &schema.SkillLifecycleSnapshot{
			Inventory: map[string]schema.SkillInventoryEntry{
				gardeningMemorySkillName: {Preload: &gardenMetadata},
			},
		},
	}
	restored, err := RestoreSessionFromMetaWithConfig(client, profile,
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly: testConfig{
				skipGitSnapshot: true,
				noSyncJobStore:  true,
			},
			spawn: spawnConfig{parentSessionID: parentID},
		})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	if restored.skillAvailableToSession(gardeningMemorySkillName) {
		t.Fatal("restored delegate unexpectedly can save memory")
	}
	if entry, ok := lifecycleInventory(restored)[gardeningMemorySkillName]; ok {
		t.Fatalf("preload record survived without a carrier: %+v", entry)
	}
}

// No production delegate can save memory (#4190), so the capability control
// uses the same construction seam on the shape the product permits: a
// save-capable root whose preload must survive.
func TestRolePreloadKeepsFollowableSkillForSaveCapableSession(t *testing.T) {
	t.Parallel()
	gardenMetadata := preloadMetadataFixture(gardeningMemorySkillName)
	followableMetadata := preloadMetadataFixture(followablePreloadName)
	s := newSession(t, withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fixture-project",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		spawn: spawnConfig{
			activatedSkillNames:  []string{gardeningMemorySkillName, followablePreloadName},
			activatedSkillBodies: []string{renderedPreloadFixture(gardeningMemorySkillName, gardeningPreloadSentinel), renderedPreloadFixture(followablePreloadName, followablePreloadSentinel)},
			frozenSkillMetadata:  []schema.FrozenSkillPreload{gardenMetadata, followableMetadata},
		},
	}))
	if !s.memorySaveInstructionsEnabled() {
		t.Fatal("fixture root must be able to save memory")
	}
	requirePreloadEnvelopes(t, llm.Request{Messages: []llm.Message{llm.System(s.cachedSystemPrompt)}},
		gardeningMemorySkillName, followablePreloadName)
	requirePreloadRecords(t, s, gardeningMemorySkillName, followablePreloadName)
	if got := s.cfg.spawn.activatedSkillBodies; len(got) != 2 {
		t.Fatalf("save-capable session preload bodies = %d, want 2", len(got))
	}
}
