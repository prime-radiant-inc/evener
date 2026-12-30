package agent

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/llm"
)

// Opaque sentinels for the operator inputs the prompt must carry. They prove
// an input crossed into the rendered prompt without pinning any prose.
const (
	sentinelProjectDoc       = "SENTINEL-PROJECT-DOC-3c1f"
	sentinelPersonalDoc      = "SENTINEL-PERSONAL-DOC-8e20"
	sentinelSkill            = "SENTINEL-SKILL-5a7d"
	sentinelAgent            = "SENTINEL-AGENT-91b4"
	sentinelRole             = "SENTINEL-ROLE-2f6e"
	sentinelActivatedSkill   = "SENTINEL-ACTIVATED-SKILL-d03a"
	sentinelBaseInstructions = "SENTINEL-BASE-INSTRUCTIONS-4f1c"
	sentinelUserInstructions = "SENTINEL-USER-INSTRUCTIONS-7b3d"
	sentinelAppend           = "SENTINEL-APPEND-9a2e"
)

// promptConfig is one real session whose system prompt the assembly tests
// render. Together the configurations execute every body in the prompt
// template; a new template branch needs a configuration that runs it. check
// pins the typed inputs that send the configuration down its branches (see the
// branch map in the collapse plan).
type promptConfig struct {
	name  string
	build func(t *testing.T) *Session
	check func(t *testing.T, d promptData)
}

func promptConfigs() []promptConfig {
	return []promptConfig{
		{"root interactive anthropic", buildRootInteractiveAnthropicSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "HasAskUser", d.HasAskUser, true)
			checkPromptInput(t, "CanDelegate", d.CanDelegate, true)
			checkPromptInput(t, "NonInteractive", d.NonInteractive, false)
			checkPromptInput(t, "TurnEndsProcess", d.TurnEndsProcess, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, true)
			checkPromptInput(t, "Surface is anthropic", d.Surface == "anthropic", true)
			checkPromptInput(t, "Role empty for the default agent", d.Role == "", true)
			checkPromptInput(t, "HasUseSkill", d.HasUseSkill, true)
			checkPromptInput(t, "skills present", len(d.Skills) > 0, true)
			checkPromptInput(t, "IsGitRepo", d.IsGitRepo, true)
			checkPromptInput(t, "commit titles present", len(d.GitRecentCommitTitles) > 0, true)
			checkPromptInput(t, "workspace tree present", d.WorkspaceTree != "", true)
			checkPromptInput(t, "build info present", d.BuildInfo != "", true)
			checkPromptInput(t, "resource caps present", d.ResourceCapsJSON != "", true)
			checkPromptInput(t, "capabilities present", len(d.Capabilities) > 0, true)
			checkPromptInput(t, "len(ProjectDocs)", len(d.ProjectDocs), 2)
			for _, doc := range d.ProjectDocs {
				checkPromptInput(t, "project doc path set", doc.Path != "", true)
			}
			var withTasks, withoutTasks, insertsParentTasks bool
			for _, a := range d.AvailableAgents {
				if len(a.TaskList) == 0 {
					withoutTasks = true
				}
				for _, entry := range a.TaskList {
					withTasks = true
					if entry.ReplacedByParentTasks {
						insertsParentTasks = true
					}
				}
			}
			checkPromptInput(t, "an available agent with tasks", withTasks, true)
			checkPromptInput(t, "an available agent without tasks", withoutTasks, true)
			checkPromptInput(t, "a task that inserts parent tasks", insertsParentTasks, true)
			for _, name := range []string{"read_transcript", "find_session_transcripts", "job_watch", "compact_context", "edit_file"} {
				checkPromptInput(t, "HasTool "+name, d.HasTool(name), true)
			}
			checkPromptInput(t, "HasTool apply_patch", d.HasTool("apply_patch"), false)
		}},
		{"root headless openai coordinator", buildRootHeadlessCoordinatorSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "NonInteractive", d.NonInteractive, true)
			checkPromptInput(t, "TurnEndsProcess", d.TurnEndsProcess, true)
			checkPromptInput(t, "HasTool job_watch", d.HasTool("job_watch"), true)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Surface is openai", d.Surface == "openai", true)
			checkPromptInput(t, "Role is the coordinator plugin body",
				d.Role == strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "coordinator").SystemPrompt), true)
			checkPromptInput(t, "HasTool apply_patch", d.HasTool("apply_patch"), true)
			checkPromptInput(t, "IsGitRepo", d.IsGitRepo, false)
			checkPromptInput(t, "workspace tree present", d.WorkspaceTree != "", true)
			checkPromptInput(t, "build info present", d.BuildInfo != "", false)
		}},
		{"root with overrides", buildRootWithOverridesSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, sentinelBaseInstructions)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, true)
			checkPromptInput(t, "UserInstructionOverride", d.UserInstructionOverride, sentinelUserInstructions)
			checkPromptInput(t, "CLIAppends holds the append file", len(d.CLIAppends) == 1 && d.CLIAppends[0] == sentinelAppend+"\n", true)
			checkPromptInput(t, "workspace inventory empty", d.WorkspaceTree == "" && d.BuildInfo == "", true)
		}},
		{"delegate that can delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 1, "") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, true)
			checkPromptInput(t, "DelegationAllowance", d.DelegationAllowance, 1)
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the delegating subagent override",
				d.Role == strings.TrimSpace(defaultDelegatingSubagentInstructions), true)
		}},
		{"leaf delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, false)
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the bundled subagent body", d.Role == bundledAgentBody(t, "subagent"), true)
		}},
		{"explorer delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "explorer") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, false)
			checkPromptInput(t, "sandbox line present", d.Sandbox != "", true)
			checkPromptInput(t, "unavailable profile tools listed", len(d.UnavailableProfileToolNames) > 0, true)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the bundled explorer body", d.Role == bundledAgentBody(t, "explorer"), true)
		}},
		{"implementer delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "implementer") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "NonInteractive", d.NonInteractive, true)
			checkPromptInput(t, "TurnEndsProcess", d.TurnEndsProcess, true)
			checkPromptInput(t, "HasTool job_watch", d.HasTool("job_watch"), true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the implementer plugin body",
				d.Role == strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "implementer").SystemPrompt), true)
		}},
		{"delegate with role override and preloaded skills", buildDelegateWithRoleOverrideSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "ActivatedSkillBodies holds the preloaded body",
				len(d.ActivatedSkillBodies) == 1 && d.ActivatedSkillBodies[0] == sentinelActivatedSkill, true)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the override", d.Role == sentinelRole, true)
		}},
		{"resumed delegate", buildResumedPromptDelegate, func(t *testing.T, d promptData) {
			// #4196: a bare `serve --resume <delegate-id>` carries no spawn parent,
			// so only the persisted meta.IsSubagent flag reports the session kind.
			// The prompt must take the subagent branches, and the tool gates that
			// read isSubagentSession must agree with it.
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
		}},
	}
}

// bundledAgentBody is the body of a bundled agent definition with its
// frontmatter stripped, the role text a builtin agent renders.
func bundledAgentBody(t *testing.T, name string) string {
	t.Helper()
	raw, err := fs.ReadFile(bundled.Agents(), name+".md")
	if err != nil {
		t.Fatalf("read bundled agent %s: %v", name, err)
	}
	doc, err := frontmatter.Parse(string(raw))
	if err != nil {
		t.Fatalf("parse bundled agent %s: %v", name, err)
	}
	return strings.TrimSpace(doc.Body)
}

// buildRootInteractiveAnthropicSession is an interactive root on the anthropic
// surface, in a real git repository with a build marker, a project doc, a
// personal doc, a skill, a state dir, and resource caps, so every data block
// renders.
func buildRootInteractiveAnthropicSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module promptfixture\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), sentinelProjectDoc+"\n")
	personalDoc := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personalDoc, sentinelPersonalDoc+"\n")
	skills := t.TempDir()
	writeSkillDirect(t, skills, "fixture-skill", "---\nname: fixture-skill\ndescription: "+sentinelSkill+"\n---\nBody.\n")
	return newSession(t,
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withProfile(newAnthropicProfile("claude-test")),
		withDir(dir),
		withEnvironmentSnapshot(),
		withConfig(SessionConfig{
			MaxSubagentDepth: 2,
			StateDir:         t.TempDir(),
			AgentsDocPath:    personalDoc,
			SkillsDirs:       []string{skills},
			testOnly: testConfig{
				environmentInfo: func(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
					info := workspace.SnapshotEnvironment(env, clk)
					info.Resources = &schema.ResourceCaps{CPUs: 4, MemoryMB: 8192}
					return info
				},
			},
		}))
}

// buildRootHeadlessCoordinatorSession is a headless root on the openai surface
// whose coordinator role arrives from the coordinator-workflow plugin. Its
// working directory holds one file and no build marker.
func buildRootHeadlessCoordinatorSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "fixture\n")
	return newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:        "coordinator",
		NonInteractive:   true,
		TurnEndsProcess:  true,
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly:         testConfig{skipGitSnapshot: true},
	})))
}

// buildRootWithOverridesSession is a root whose base instructions come from a
// --system-prompt file, with one append file and a user instruction override,
// in an empty working directory, so the file inventory is absent.
func buildRootWithOverridesSession(t *testing.T) *Session {
	t.Helper()
	files := t.TempDir()
	base := filepath.Join(files, "base.md")
	appended := filepath.Join(files, "append.md")
	writeTestFile(t, base, sentinelBaseInstructions+"\n")
	writeTestFile(t, appended, sentinelAppend+"\n")
	return newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		MaxSubagentDepth:        2,
		AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		SystemPromptFile:        base,
		SystemPromptAppend:      []string{appended},
		UserInstructionOverride: sentinelUserInstructions,
		testOnly:                testConfig{skipGitSnapshot: true},
	}))
}

// buildPromptDelegate prepares a real delegate through the stable create path. An
// allowance above zero lets the delegate delegate in turn. The parent's fake
// bwrap prober lets a read-only delegate (explorer) resolve its sandbox
// without a bwrap binary on the host.
func buildPromptDelegate(t *testing.T, allowance int, agentType string) *Session {
	t.Helper()
	cfg := SessionConfig{
		MaxSubagentDepth: 2,
		StateDir:         t.TempDir(),
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly: testConfig{
			skipGitSnapshot: true,
			sandboxProber:   bwrapCapableProber(t.TempDir()),
		},
	}
	if agentType == "implementer" {
		// The implementer runs under a headless one-shot coordinator, the way
		// `evener run` drives it, so its prompt takes the one-shot branches.
		cfg.NonInteractive = true
		cfg.TurnEndsProcess = true
	}
	parent := newSession(t, withDir(t.TempDir()), withConfig(cfg))
	if agentType == "implementer" {
		parent.pluginAgents[agentType] = coordinatorWorkflowAgentForTest(t, agentType)
	}
	prepared := prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType, DelegationAllowance: &allowance})
	child := prepared.sub.sess
	t.Cleanup(func() {
		child.Close()
	})
	return child
}

// buildDelegateWithRoleOverrideSession is a hand-built depth-1 delegate
// carrying a role override and preloaded skill bodies, the inputs the spawn
// path hands a child.
func buildDelegateWithRoleOverrideSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		spawn: spawnConfig{
			parentSessionID:      "01PARENT",
			depth:                1,
			subagentTask:         "perform the delegated task",
			rolePromptOverride:   sentinelRole,
			activatedSkillBodies: []string{sentinelActivatedSkill},
		},
		testOnly: testConfig{skipGitSnapshot: true},
	}))
}

// buildResumedPromptDelegate restores a persisted delegate with an empty spawn
// carrier (see restoreBareResumeSubagent), so only the persisted meta.IsSubagent
// flag reports the session kind (#4196).
func buildResumedPromptDelegate(t *testing.T) *Session {
	t.Helper()
	return restoreBareResumeSubagent(t, schema.SessionMeta{
		ID:              "resumed-prompt-delegate",
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
		ParentSessionID: "01RESUMEDPARENT",
		Config:          (SessionConfig{MaxSubagentDepth: 2}).toSnapshot(),
	}, RestoreSessionConfig{
		StateDir:      filepath.Join(t.TempDir(), "state"),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
}

// TestSystemPromptRendersForEveryConfiguration renders each configuration
// through the session's own render path. text/template reports a bad field or
// method reference only in a branch it executes, so this is the check that
// every body of the template still runs.
func TestSystemPromptRendersForEveryConfiguration(t *testing.T) {
	t.Parallel()
	for _, cfg := range promptConfigs() {
		t.Run(cfg.name, func(t *testing.T) {
			t.Parallel()
			s := cfg.build(t)
			prompt, warning, _ := s.renderSystemPrompt(s.env)
			if warning != "" {
				t.Fatalf("render failed: %s", warning)
			}
			if strings.TrimSpace(prompt) == "" {
				t.Fatal("rendered an empty prompt")
			}
		})
	}
}

// TestPromptDataTypedInputs checks the typed inputs buildPromptData computes
// for each configuration. The template cannot notice a wrong input, and these
// values are also the premises that let the configurations run every template
// body (see the branch map in the collapse plan).
func TestPromptDataTypedInputs(t *testing.T) {
	t.Parallel()
	for _, cfg := range promptConfigs() {
		t.Run(cfg.name, func(t *testing.T) {
			t.Parallel()
			s := cfg.build(t)
			data, _ := s.buildPromptData(s.env)
			cfg.check(t, data)
		})
	}
}

func checkPromptInput[T comparable](t *testing.T, name string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %#v, want %#v", name, got, want)
	}
}

// TestPromptDataDetachCapability proves promptData carries the execution
// environment's own detach answer, the same capability the shell schema reads
// (#4922): a sandboxed delegate's environment refuses DetachCommand, while a
// plain delegate's environment reports its platform's answer.
func TestPromptDataDetachCapability(t *testing.T) {
	t.Parallel()
	sandboxed := buildPromptDelegate(t, 0, "explorer")
	requireDetachUnsupported(t, sandboxed)
	sandboxedData, _ := sandboxed.buildPromptData(sandboxed.env)
	if sandboxedData.DetachSupported {
		t.Error("promptData.DetachSupported = true for a sandboxed delegate whose environment refuses DetachCommand")
	}

	plain := buildPromptDelegate(t, 0, "")
	reporter, ok := plain.env.(execenv.DetachSupportReporter)
	if !ok {
		t.Fatalf("plain delegate environment %T does not report detach capability", plain.env)
	}
	plainData, _ := plain.buildPromptData(plain.env)
	if plainData.DetachSupported != reporter.DetachSupported() {
		t.Errorf("promptData.DetachSupported = %v, want the environment's %v", plainData.DetachSupported, reporter.DetachSupported())
	}
}

// TestInteractiveEntityLinksGatedOffForAskResponder pins the gate to raw
// cfg.NonInteractive rather than noOneToAsk: `evener run --ask-responder`
// attaches a responder so the session has someone to ask, yet it remains a
// one-shot headless process whose prompt must not spend interactive-only
// guidance.
func TestInteractiveEntityLinksGatedOffForAskResponder(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		NonInteractive:       true,
		AskResponderAttached: true,
		AgentsDocPath:        filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	data, _ := s.buildPromptData(s.env)
	checkPromptInput(t, "NonInteractive (someone to ask)", data.NonInteractive, false)
	checkPromptInput(t, "InteractiveEntityLinks", data.InteractiveEntityLinks, false)
}

// TestInteractiveEntityLinksAppliesWithBaseInstructionsOverride proves that an
// interactive root session launched with a custom system prompt file still
// receives the interactive entity-link branch.
func TestInteractiveEntityLinksAppliesWithBaseInstructionsOverride(t *testing.T) {
	t.Parallel()
	base := promptData{
		BaseInstructionsOverride: sentinelBaseInstructions,
		ResultToolName:           "communicate",
	}
	withLinks := base
	withLinks.InteractiveEntityLinks = true
	without, err := executeSystemPromptTemplate(base)
	if err != nil {
		t.Fatalf("executeSystemPromptTemplate(without): %v", err)
	}
	with, err := executeSystemPromptTemplate(withLinks)
	if err != nil {
		t.Fatalf("executeSystemPromptTemplate(with): %v", err)
	}
	if with == without {
		t.Fatalf("InteractiveEntityLinks=true produced identical prompt under BaseInstructionsOverride")
	}
}

// TestSystemPromptCarriesEachOperatorInputOnce proves each operator input
// crosses into the rendered prompt exactly once, using opaque sentinels, so a
// dropped input and a doubled one both fail.
func TestSystemPromptCarriesEachOperatorInputOnce(t *testing.T) {
	t.Parallel()
	root := buildRootInteractiveAnthropicSession(t)
	root.pluginAgents["sentinel-agent"] = plugin.Agent{Name: "sentinel-agent", Description: sentinelAgent}
	cases := []struct {
		name      string
		session   *Session
		sentinels []string
	}{
		{"root inputs", root, []string{sentinelProjectDoc, sentinelPersonalDoc, sentinelSkill, sentinelAgent}},
		{"root overrides", buildRootWithOverridesSession(t), []string{sentinelBaseInstructions, sentinelAppend, sentinelUserInstructions}},
		{"delegate spawn inputs", buildDelegateWithRoleOverrideSession(t), []string{sentinelRole, sentinelActivatedSkill}},
	}
	for _, tc := range cases {
		prompt, warning, _ := tc.session.renderSystemPrompt(tc.session.env)
		if warning != "" {
			t.Fatalf("%s: render failed: %s", tc.name, warning)
		}
		for _, sentinel := range tc.sentinels {
			if got := strings.Count(prompt, sentinel); got != 1 {
				t.Errorf("%s: %s appears %d times in the rendered prompt, want 1", tc.name, sentinel, got)
			}
		}
	}
}

// systemPromptSection returns the section opened by heading through, but not
// including, the next top-level section heading.
func systemPromptSection(t *testing.T, prompt, heading string) string {
	t.Helper()
	_, rest, ok := strings.Cut(prompt, "\n"+heading+"\n")
	if !ok {
		t.Fatalf("system prompt has no %q section", heading)
	}
	section, _, _ := strings.Cut(rest, "\n## ")
	return heading + "\n" + section + "\n"
}

// renderPromptChecked renders s's system prompt and fails the test if template
// rendering returned a warning.
func renderPromptChecked(t *testing.T, s *Session) string {
	t.Helper()
	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt: %s", warning)
	}
	return prompt
}

// basePromptInstructions excludes transcluded files and facts from checks of
// the built-in guidance, just as the offline prompt evaluator does.
func basePromptInstructions(t *testing.T, prompt string) string {
	t.Helper()
	if opening, context, found := strings.Cut(prompt, "\n<launch-context>\n"); found {
		_, guidance, ok := strings.Cut(context, "\n</launch-context>\n")
		if !ok {
			t.Fatal("system prompt has an unclosed <launch-context>")
		}
		prompt = opening + "\n" + guidance
	}
	body, _, ok := strings.Cut(prompt, "\n<environment>\n")
	if !ok {
		t.Fatalf("system prompt has no <environment> block")
	}
	return body
}

// operationalPromptBody returns the opening identity and operational guidance
// bullets before the first conditional section heading or environment block.
func operationalPromptBody(t *testing.T, prompt string) string {
	t.Helper()
	body := basePromptInstructions(t, prompt)
	for _, marker := range []string{"\n## ", "\nCurrent role/session:\n"} {
		body, _, _ = strings.Cut(body, marker)
	}
	body = strings.TrimSpace(body)
	if body == "" {
		t.Fatalf("system prompt has empty operational body")
	}
	return body
}

// promptValue is one value the session computes for its prompt, named for the
// failure message.
type promptValue struct {
	name  string
	value string
}

// TestSystemPromptRendersTheSessionData proves each value the session computes
// for its prompt reaches the rendered prompt. These are Go-generated facts and
// contract names the model acts on (the working directory, the sandbox, a
// skill's catalog name, an agent_type for delegate), not prose; operator-written
// content is TestSystemPromptCarriesEachOperatorInputOnce's job. Each
// configuration lists the values its template branches render, per the branch
// map in the collapse plan. An empty value is skipped: TestPromptDataTypedInputs
// pins which values each configuration has.
func TestSystemPromptRendersTheSessionData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		build  func(t *testing.T) *Session
		values func(d promptData) []promptValue
	}{
		{
			name: "root interactive anthropic",
			build: func(t *testing.T) *Session {
				s := buildRootInteractiveAnthropicSession(t)
				// No prose uses this name, so finding it proves the agents list
				// rendered it.
				s.pluginAgents["fixture-agent-6d2b"] = plugin.Agent{Name: "fixture-agent-6d2b", Description: "Fixture agent."}
				return s
			},
			values: func(d promptData) []promptValue {
				values := append(environmentPromptValues(d),
					promptValue{"git branch", d.GitBranch},
					promptValue{"workspace tree", d.WorkspaceTree},
					promptValue{"build info", d.BuildInfo},
				)
				for _, title := range d.GitRecentCommitTitles {
					values = append(values, promptValue{"recent commit", title})
				}
				for _, skill := range d.Skills {
					values = append(values,
						promptValue{"skill catalog name", skill.CatalogNameOrName()},
						promptValue{"skill description", skill.Description},
					)
				}
				for _, agent := range d.AvailableAgents {
					// The roster states the role and its tasks. A role's callable
					// tools live in the delegate schema, so they are not a prompt
					// value this test can require.
					values = append(values, promptValue{"agent name", agent.Name})
					for _, task := range agent.TaskList {
						values = append(values, promptValue{"agent task", task.Title})
					}
				}
				for _, doc := range d.ProjectDocs {
					values = append(values, promptValue{"project doc path", doc.Path})
				}
				return values
			},
		},
		{
			name:  "explorer delegate",
			build: func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "explorer") },
			values: func(d promptData) []promptValue {
				values := environmentPromptValues(d)
				for _, name := range d.CallableToolNames {
					values = append(values, promptValue{"callable tool", name})
				}
				for _, name := range d.UnavailableProfileToolNames {
					values = append(values, promptValue{"unavailable profile tool", name})
				}
				return values
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := tc.build(t)
			prompt, warning, _ := s.renderSystemPrompt(s.env)
			if warning != "" {
				t.Fatalf("render failed: %s", warning)
			}
			data, _ := s.buildPromptData(s.env)
			for _, v := range tc.values(data) {
				if v.value != "" && !strings.Contains(prompt, v.value) {
					t.Errorf("%s %q is missing from the rendered prompt", v.name, v.value)
				}
			}
		})
	}
}

// environmentPromptValues lists the environment facts every configuration
// renders.
func environmentPromptValues(d promptData) []promptValue {
	values := []promptValue{
		{"working directory", d.WorkingDir},
		{"platform", d.Platform},
		{"OS version", d.OSVersion},
		{"date", d.Today},
		{"model", d.Model},
		{"knowledge cutoff", d.KnowledgeCutoff},
		{"resource caps", d.ResourceCapsJSON},
		{"sandbox", d.Sandbox},
	}
	for _, line := range d.Capabilities {
		values = append(values, promptValue{"capability line", line})
	}
	return values
}

// TestSystemPromptLoadedSources checks the PROMPT_LOADED sources: one per
// input to the prompt, in order, with the template's size equal to the
// rendered prompt's.
func TestSystemPromptLoadedSources(t *testing.T) {
	t.Parallel()
	overrides := buildRootWithOverridesSession(t)
	cases := []struct {
		name string
		s    *Session
		want []string
	}{
		{"root with overrides", overrides, []string{
			"cli:" + overrides.cfg.SystemPromptFile,
			systemPromptTemplateLabel,
			"agent:default",
			"append:" + overrides.cfg.SystemPromptAppend[0],
		}},
		{"root headless openai coordinator", buildRootHeadlessCoordinatorSession(t), []string{
			systemPromptTemplateLabel,
			"config:role_prompt_override",
		}},
		{"explorer delegate", buildPromptDelegate(t, 0, "explorer"), []string{
			systemPromptTemplateLabel,
			"config:role_prompt_override",
		}},
	}
	for _, tc := range cases {
		var got []string
		for _, src := range tc.s.promptSourceLog {
			got = append(got, src.Label)
			if src.Label == systemPromptTemplateLabel && src.Size != len(tc.s.cachedSystemPrompt) {
				t.Errorf("%s: template source size %d, want the rendered prompt's %d", tc.name, src.Size, len(tc.s.cachedSystemPrompt))
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: sources = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := drainPromptLoadedLabels(overrides); !slices.Equal(got, cases[0].want) {
		t.Errorf("PROMPT_LOADED events = %q, want %q", got, cases[0].want)
	}
}

// TestSystemPromptDiagramGuidanceClaimsNoRendering pins the #3455 fix: the
// diagram guidance must not tell the model that the reader's app renders
// mermaid, because some clients (the one-shot `evener run` CLI) show the
// ```mermaid fence as its source. The guidance itself stays, because
// the web hub and native app do render it.
func TestSystemPromptDiagramGuidanceClaimsNoRendering(t *testing.T) {
	t.Parallel()
	s := buildRootInteractiveAnthropicSession(t)
	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("render failed: %s", warning)
	}
	if strings.Contains(prompt, "which the user's app renders") {
		t.Errorf("the diagram guidance still claims the reader's app renders mermaid, false on the TUI and one-shot `evener run`:\n%s", prompt)
	}
	if !strings.Contains(prompt, "```mermaid") {
		t.Errorf("the mermaid diagram guidance is missing from the rendered prompt")
	}
}

// TestSystemPromptTier1DelegateAndTaskListAlignment verifies structural prompt
// gating: delegate and task_list follow CallableTools directly, delegate omits
// tool_search indirection, and task_list folds inline into the core ethos
// without adding a standalone bullet or appearing when unavailable.
func TestSystemPromptTier1DelegateAndTaskListAlignment(t *testing.T) {
	t.Parallel()
	agents := []agentEntry{{Name: "reviewer", Description: "Reviews code."}}
	withUpfront, err := executeSystemPromptTemplate(promptData{
		ResultToolName:  "communicate",
		TurnEndsProcess: true,
		AvailableAgents: agents,
		CallableTools: map[string]bool{
			"communicate": true,
			"delegate":    true,
			"task_list":   true,
			"job_watch":   true,
			"tool_search": true,
		},
	})
	if err != nil {
		t.Fatalf("render upfront: %v", err)
	}
	upfrontBody := operationalPromptBody(t, withUpfront)
	if !strings.Contains(upfrontBody, "`delegate`") || strings.Contains(upfrontBody, "`tool_search`") {
		t.Errorf("upfront delegate prompt should name `delegate` directly without `tool_search`:\n%s", upfrontBody)
	}
	if !strings.Contains(upfrontBody, "`task_list`") {
		t.Errorf("upfront prompt missing `task_list`:\n%s", upfrontBody)
	}
	if !strings.Contains(withUpfront, "<available_agents>") {
		t.Errorf("upfront delegate prompt missing <available_agents>:\n%s", withUpfront)
	}

	withoutTaskAndWatch, err := executeSystemPromptTemplate(promptData{
		ResultToolName:  "communicate",
		TurnEndsProcess: true,
		AvailableAgents: agents,
		CallableTools: map[string]bool{
			"communicate": true,
			"delegate":    true,
			"tool_search": true,
		},
	})
	if err != nil {
		t.Fatalf("render without task_list/job_watch: %v", err)
	}
	withoutBody := operationalPromptBody(t, withoutTaskAndWatch)
	if strings.Contains(withoutBody, "`task_list`") {
		t.Errorf("prompt without task_list must not mention it:\n%s", withoutBody)
	}
	if upfrontBullets, withoutBullets := strings.Count(upfrontBody, "\n- "), strings.Count(withoutBody, "\n- "); upfrontBullets != withoutBullets {
		t.Errorf("adding task_list changed bullet count (%d vs %d); fold task_list inline into Bullet 3:\n%s", upfrontBullets, withoutBullets, upfrontBody)
	}

	withoutDelegate, err := executeSystemPromptTemplate(promptData{
		ResultToolName:  "communicate",
		AvailableAgents: agents,
		CallableTools:   map[string]bool{"communicate": true, "tool_search": true},
	})
	if err != nil {
		t.Fatalf("render without delegate: %v", err)
	}
	if noDelBody := operationalPromptBody(t, withoutDelegate); strings.Contains(noDelBody, "`delegate`") || strings.Contains(noDelBody, "`tool_search`") || strings.Contains(withoutDelegate, "<available_agents>") {
		t.Errorf("prompt without delegate should omit delegate, tool_search, and <available_agents>:\n%s", withoutDelegate)
	}
}

func TestAgentEntryConciseDescription(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "   \n\t ", ""},
		{"first sentence keeps embedded dot", "Checks v1.0 files. Details follow.", "Checks v1.0 files."},
		{"long single sentence truncated", strings.Repeat("a", 170) + ".", strings.Repeat("a", 157) + "..."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := (agentEntry{Description: tc.in}).ConciseDescription(); got != tc.want {
				t.Errorf("ConciseDescription(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// drainPromptLoadedLabels reads the buffered startup events without
// blocking and returns the PROMPT_LOADED labels in emission order.
func drainPromptLoadedLabels(s *Session) []string {
	var labels []string
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return labels
			}
			if d, isPromptLoaded := ev.Data.(events.PromptLoadedData); isPromptLoaded {
				labels = append(labels, d.Label)
			}
		default:
			return labels
		}
	}
}

func TestResolveRolePrompt(t *testing.T) {
	t.Parallel()
	agents := fstest.MapFS{
		"scout.md":  {Data: []byte("---\nname: scout\n---\n\n  Scout body.  \n")},
		"empty.md":  {Data: []byte("---\nname: empty\n---\n")},
		"broken.md": {Data: []byte("---\n: bad: yaml: [unclosed\n---\nbody\n")},
	}
	cases := []struct {
		name       string
		override   string
		agent      string
		wantBody   string
		wantSource *promptSource
	}{
		{"override wins, trimmed", "  Override body. ", "scout", "Override body.", &promptSource{Label: "config:role_prompt_override", Size: len("Override body.")}},
		{"bundled body without frontmatter", "", "scout", "Scout body.", &promptSource{Label: "agent:scout", Size: len("Scout body.")}},
		{"an empty body keeps its source", "", "empty", "", &promptSource{Label: "agent:empty", Size: 0}},
		{"unparseable definition", "", "broken", "", nil},
		{"no definition", "", "missing", "", nil},
	}
	for _, tc := range cases {
		body, source := resolveRolePrompt(tc.override, tc.agent, agents)
		if body != tc.wantBody {
			t.Errorf("%s: body = %q, want %q", tc.name, body, tc.wantBody)
		}
		switch {
		case tc.wantSource == nil && source != nil:
			t.Errorf("%s: source = %+v, want none", tc.name, *source)
		case tc.wantSource != nil && (source == nil || *source != *tc.wantSource):
			t.Errorf("%s: source = %v, want %+v", tc.name, source, *tc.wantSource)
		}
	}
}

func TestCollapseBlankLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		{"\n\n\n", "\n\n"},
		{"\n\n\n\n", "\n\n"},
		{"\n\n", "\n\n"},
		{"a\n\n\nb", "a\n\nb"},
		{"a\n\nb", "a\n\nb"},
		{"no newlines", "no newlines"},
	}
	for _, tt := range tests {
		got := collapseBlankLines(tt.in)
		if got != tt.want {
			t.Errorf("collapseBlankLines(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// The sandbox line of the system prompt tells the model whether its network is
// on or off, so the two policies must render differently.
func TestSandboxPromptBoundaryDisclosesTheNetworkDecision(t *testing.T) {
	t.Parallel()
	off := sandboxPromptBoundary(agenttest.NetworkEnv(t, false).Sandbox)
	on := sandboxPromptBoundary(agenttest.NetworkEnv(t, true).Sandbox)
	if off == "" || on == "" || off == on {
		t.Fatalf("network off renders %q and network on renders %q, want two different lines", off, on)
	}
}

// The system prompt is sent as a leading text part of the user message, and the
// caller's message is left as it was.
func TestPrependSystemPromptToUserMessage(t *testing.T) {
	t.Parallel()
	user := llm.User("question")

	withPrompt := prependSystemPromptToUserMessage("be brief", user)
	if len(withPrompt.Content) != 2 || withPrompt.Content[0].Kind != llm.ContentText ||
		withPrompt.Content[0].Text != "be brief\n\n" || withPrompt.Content[1].Text != "question" {
		t.Fatalf("combined content = %+v, want the prompt part then the user part", withPrompt.Content)
	}
	if len(user.Content) != 1 {
		t.Fatalf("the caller's message grew to %d parts", len(user.Content))
	}
}

func TestContextLengthGuidanceFollowsTheCompactTool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, revoke string }{
		{"with-compact-tool", ""},
		{"without-compact-tool", "compact_context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if tc.revoke != "" {
				s.reg.Remove(tc.revoke)
				refreshModelFacingCaches(s)
			}
			registered := tc.revoke == ""
			checkPromptInput(t, "canInstructTool compact_context", s.canInstructTool("compact_context"), registered)
			advertised := hasToolDef(s.ToolDefinitions(), "compact_context")
			checkPromptInput(t, "advertised compact_context", advertised, registered)
			data, _ := s.buildPromptData(s.env)
			checkPromptInput(t, "HasTool compact_context", data.HasTool("compact_context"), advertised)
			body := operationalPromptBody(t, renderPromptChecked(t, s))
			if got := strings.Contains(body, "compact_context"); got != advertised {
				t.Fatalf("operational prompt mentions compact_context = %v, want %v:\n%s", got, advertised, body)
			}
			nudge := selfCompactNudge(s.canInstructTool("compact_context"), nil)
			checkPromptInput(t, "selfCompactNudge names compact_context", strings.Contains(nudge, "compact_context"), registered)
		})
	}
}
