package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestGuideDisclosures_RunCodeAgentCallsWantWorkflowGuide(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	out := s.classifyToolRoundDisclosures(
		[]llm.ToolCallData{{ID: "call_1", Name: "run_code", Type: "function"}},
		[]tool.ExecResult{{
			Output: "cell finished",
			CodeCallEvidence: &schema.CodeCallEvidence{
				AgentCalls: []schema.CodeAgentCallRecord{{DelegateID: "dlg_1"}},
			},
		}},
	)
	if !out.guideWants[4] {
		t.Fatal("run_code result carrying AgentCalls did not request writing-code-workflows")
	}
	if !out.needReadTranscript {
		t.Fatal("run_code result carrying AgentCalls did not request read_transcript")
	}
	if out.guideWants[0] {
		t.Fatal("run_code result carrying inline AgentCalls requested the running-jobs guide, but inline agents settle before the cell returns")
	}
	if out.jobLeadNote != "" {
		t.Fatalf("run_code result carrying inline AgentCalls set jobLeadNote %q, but inline agents get no completion wake", out.jobLeadNote)
	}

	// A nested background delegate launched inside the cell through
	// tools.delegate is not cell-owned, so it must still request the job guide.
	nested := s.classifyToolRoundDisclosures(
		[]llm.ToolCallData{{ID: "call_2", Name: "run_code", Type: "function"}},
		[]tool.ExecResult{{
			Output: "cell finished",
			CodeCallEvidence: &schema.CodeCallEvidence{
				ToolCalls: []schema.CodeToolCallRecord{{Tool: "delegate", OK: true}},
			},
		}},
	)
	if !nested.guideWants[0] {
		t.Fatal("run_code result carrying a successful nested delegate call did not request the delegate/job guide")
	}
	if nested.jobLeadNote == "" {
		t.Fatal("run_code result carrying a successful nested delegate call did not set a job lead note")
	}
	if !nested.needDelegateSend {
		t.Fatal("run_code result carrying a successful nested delegate call did not request delegate_send disclosure")
	}
	s.steerToolRoundSchemaDisclosures(nested)
	msgs := s.drainSteeringForCommunicate()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, `"name":"delegate_send"`) || !strings.Contains(msgs[0].Text, `"max_wait_ms"`) {
		t.Fatalf("nested delegate steering = %+v, want one delegate_send schema disclosure", msgs)
	}

	errOut := s.classifyToolRoundDisclosures(
		[]llm.ToolCallData{{ID: "call_err", Name: "run_code", Type: "function"}},
		[]tool.ExecResult{{
			Output:  "TypeError: bad option",
			IsError: true,
		}},
	)
	if !errOut.guideWants[3] {
		t.Fatal("failed run_code result did not request using-code-mode auto-disclosure")
	}
}

// stubCodeAgentHost keeps only the child-session launch out of the E2E test:
// the code worker frame, the bridge's AgentCalls evidence, and the disclosure
// delivery are the production paths.
type stubCodeAgentHost struct{}

func (stubCodeAgentHost) Run(context.Context, context.Context, string, string, codemode.BridgeAgentRunRequest) (codemode.BridgeAgentResult, error) {
	return codemode.BridgeAgentResult{
		DelegateID: "dlg_stub",
		Status:     "completed",
		Text:       "inline agent finished",
		Record:     &schema.CodeAgentCallRecord{DelegateID: "dlg_stub", Status: "completed"},
	}, nil
}

func (stubCodeAgentHost) Spawn(context.Context, context.Context, string, string, codemode.BridgeAgentRunRequest) (codemode.BridgeAgentSpawnResult, error) {
	return codemode.BridgeAgentSpawnResult{ID: "dlg_stub"}, nil
}

func (stubCodeAgentHost) Send(context.Context, context.Context, string, string, codemode.BridgeAgentSendRequest) (codemode.BridgeAgentResult, error) {
	return codemode.BridgeAgentResult{DelegateID: "dlg_stub", Status: "completed"}, nil
}

func (stubCodeAgentHost) Wait(_ context.Context, id string) (codemode.BridgeAgentResult, error) {
	return codemode.BridgeAgentResult{DelegateID: id, Status: "completed"}, nil
}

func (stubCodeAgentHost) Stop(context.Context, string) (any, error) { return nil, nil }

func (stubCodeAgentHost) TeardownCell(context.Context, string) []string { return nil }

// TestGuideDisclosures_RunCodeFailedCellAutoDisclosesUsingCodeMode runs a real
// tool round: a failed run_code cell must deliver the bundled using-code-mode
// guide on the next model request.
func TestGuideDisclosures_RunCodeFailedCellAutoDisclosesUsingCodeMode(t *testing.T) {
	t.Parallel()
	pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, eval codemodewire.Frame, _ *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
		done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
			OK:        false,
			ErrorCode: "cell_error",
			Error:     "TypeError: boom",
		})
		_ = send(done)
	})
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_fail", "throw new Error('boom')", "run a failing cell"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		codeWorkerPool: pool,
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "run a failing cell", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 model requests, got %d", len(reqs))
	}
	if got := countSkillContextEnvelopes(t, reqs[1], skill.UsingCodeModeSkillName); got != 1 {
		t.Fatalf("after failed run_code cell: using-code-mode envelopes = %d, want 1; result=%q", got, toolResultTextForCall(reqs[1], "rc_fail"))
	}
	requireSkillInventoryOrdinary(t, sess, skill.UsingCodeModeSkillName, "auto_disclosure")
}

// TestGuideDisclosures_RunCodeInlineAgentDisclosesWorkflowGuide runs a real
// tool round: a run_code cell whose evidence records an inline agent call must
// deliver the writing-code-workflows guide but not the running-jobs guide on
// the next model request, because inline agents settle before the cell returns.
func TestGuideDisclosures_RunCodeInlineAgentDisclosesWorkflowGuide(t *testing.T) {
	t.Parallel()
	pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
		args, _ := json.Marshal(map[string]any{"prompt": "inline child", "intent": "run inline agent"})
		call, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_agent", codemodewire.HostCallPayload{
			Method: "agent_run",
			Args:   args,
		})
		if err := send(call); err != nil {
			return
		}
		if _, err := fr.ReadFrame(); err != nil {
			return
		}
		done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
			OK:         true,
			ResultText: "agent finished",
		})
		_ = send(done)
	})
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_agent", "await agents.run({ prompt: 'inline child' })", "run an inline agent"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		codeWorkerPool: pool,
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	defer sess.Close()
	sess.codeMode.SetAgentHost(stubCodeAgentHost{})

	if _, err := sess.ProcessInput(tripwireCtx(t), "run an inline agent", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 model requests, got %d", len(reqs))
	}
	if got := countSkillContextEnvelopes(t, reqs[1], skill.WritingCodeWorkflowsSkillName); got != 1 {
		t.Fatalf("after inline agents.run: writing-code-workflows envelopes = %d, want 1; result=%q", got, toolResultTextForCall(reqs[1], "rc_agent"))
	}
	requireSkillInventoryOrdinary(t, sess, skill.WritingCodeWorkflowsSkillName, "auto_disclosure")
	if got := countSkillContextEnvelopes(t, reqs[1], skill.RunningJobsSkillName); got != 0 {
		t.Fatalf("after inline agents.run: running-jobs envelopes = %d, want 0; result=%q", got, toolResultTextForCall(reqs[1], "rc_agent"))
	}
}

func TestCodeModeSkills_ProjectOverrideAndFrozenPreloadStayAvailableWithoutCodeMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{skill.UsingCodeModeSkillName, skill.WritingCodeWorkflowsSkillName} {
		skillDir := filepath.Join(dir, ".agents", "skills", name)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		content := "---\nname: " + name + "\ndescription: Project override for " + name + ".\n---\nPROJECT_OVERRIDE_" + name + "\n"
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s SKILL.md: %v", name, err)
		}
	}

	sess := newSession(t, withDir(dir), withConfig(SessionConfig{
		StateDir:      t.TempDir(),
		CodeMode:      false,
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	defer sess.Close()

	prompt, _, _ := sess.renderSystemPrompt(sess.currentEnv())
	for _, name := range []string{skill.UsingCodeModeSkillName, skill.WritingCodeWorkflowsSkillName} {
		if !strings.Contains(prompt, "- "+name+": Project override for "+name+".") {
			t.Fatalf("CodeMode=false prompt omitted project override %q", name)
		}
		rawArgs, _ := json.Marshal(map[string]any{"skill_name": name, "intent": "Load project override"})
		res := sess.dispatchToolCall(tripwireCtx(t), llm.ToolCallData{ID: "c_" + name, Name: "use_skill", Type: "function", Arguments: rawArgs}, false)
		if res.IsError || !strings.Contains(res.Output, "PROJECT_OVERRIDE_"+name) {
			t.Fatalf("project override %q failed in CodeMode=false session: isErr=%v out=%q", name, res.IsError, res.Output)
		}
	}

	// A child whose checkout only discovers the bundled copy must still keep a
	// frozen project preload whose recorded Source differs from the bundled path,
	// while dropping a genuinely bundled preload when CodeMode=false.
	child := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		StateDir:      t.TempDir(),
		CodeMode:      false,
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	defer child.Close()
	bundledEntry := child.skills.Catalog().Entries[skill.WritingCodeWorkflowsSkillName]
	child.cfg.spawn.activatedSkillNames = []string{skill.UsingCodeModeSkillName, skill.WritingCodeWorkflowsSkillName}
	child.cfg.spawn.activatedSkillBodies = []string{"PROJECT_OVERRIDE", "BUNDLED_BODY"}
	child.cfg.spawn.frozenSkillMetadata = []schema.FrozenSkillPreload{
		{Name: skill.UsingCodeModeSkillName, Source: filepath.Join(dir, ".agents", "skills", skill.UsingCodeModeSkillName, "SKILL.md")},
		{Name: skill.WritingCodeWorkflowsSkillName, Source: bundledEntry.Meta.SkillFile},
	}
	child.dropUnavailableSkillPreloads()
	if len(child.cfg.spawn.activatedSkillNames) != 1 || child.cfg.spawn.activatedSkillNames[0] != skill.UsingCodeModeSkillName {
		t.Fatalf("dropUnavailableSkillPreloads kept %v, want only frozen project override [%s]", child.cfg.spawn.activatedSkillNames, skill.UsingCodeModeSkillName)
	}
}

func countSkillContextEnvelopesInText(t *testing.T, content, skillName string) int {
	t.Helper()
	const open, closeTag = "<skill-context>\n", "\n</skill-context>"
	rest := content
	count := 0
	for {
		i := strings.Index(rest, open)
		if i < 0 {
			return count
		}
		rest = rest[i+len(open):]
		j := strings.Index(rest, closeTag)
		if j < 0 {
			return count
		}
		var doc skill.SkillDocument
		if err := json.Unmarshal([]byte(rest[:j]), &doc); err == nil && doc.Name == skillName {
			if doc.Source == "" || strings.TrimSpace(doc.Instructions) == "" {
				t.Fatalf("skill-context envelope for %q missing source or instructions: %+v", skillName, doc)
			}
			count++
		}
		rest = rest[j+len(closeTag):]
	}
}

func countSkillContextEnvelopes(t *testing.T, req llm.Request, skillName string) int {
	t.Helper()
	count := 0
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			switch part.Kind {
			case llm.ContentText:
				count += countSkillContextEnvelopesInText(t, part.Text, skillName)
			case llm.ContentToolResult:
				if part.ToolResult != nil {
					if text, ok := part.ToolResult.Content.(string); ok {
						count += countSkillContextEnvelopesInText(t, text, skillName)
					}
				}
			}
		}
	}
	return count
}

func requireSkillInventoryOrdinary(t *testing.T, s *Session, skillName, wantRoute string) schema.OrdinarySkillActivation {
	t.Helper()
	s.mu.Lock()
	entry := s.skills.Lifecycle().Inventory[skillName]
	obligations := append([]schema.SkillDeliveryObligation(nil), s.skills.Lifecycle().Obligations...)
	s.mu.Unlock()
	if entry.Ordinary == nil {
		t.Fatalf("skillLifecycle.Inventory[%q].Ordinary = nil, want active record (obligations=%+v)", skillName, obligations)
	}
	if entry.Ordinary.Route != wantRoute {
		t.Fatalf("skillLifecycle.Inventory[%q].Ordinary.Route = %q, want %q", skillName, entry.Ordinary.Route, wantRoute)
	}
	if entry.Ordinary.UserAuthorized {
		t.Fatalf("skillLifecycle.Inventory[%q].Ordinary.UserAuthorized = true, want false", skillName)
	}
	if entry.Ordinary.Identity.Name != skillName || entry.Ordinary.Identity.RenderedDigest == "" || entry.Ordinary.Identity.Source == "" {
		t.Fatalf("skillLifecycle.Inventory[%q].Ordinary.Identity incomplete: %+v", skillName, entry.Ordinary.Identity)
	}
	return *entry.Ordinary
}

func TestAutoDisclosedGuideSkills_OmittedFromTurn1Catalog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSkillMD(t, dir, "project-skill", "---\nname: project-skill\ndescription: Project skill\n---\nBody.\n")

	sess := newSession(t, withDir(dir), withConfig(SessionConfig{
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "guide-catalog-test",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))

	data, _ := sess.buildPromptData(sess.currentEnv())
	for _, hidden := range []string{skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName, skill.UsingWorktreesSkillName} {
		if slices.ContainsFunc(data.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == hidden }) {
			t.Fatalf("Turn-1 data.Skills unexpectedly contains auto-disclosed guide %q", hidden)
		}
	}
	for _, kept := range []string{"doctoring-evener", skill.GardeningMemorySkillName, "project-skill"} {
		if !slices.ContainsFunc(data.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == kept }) {
			t.Fatalf("Turn-1 data.Skills missing expected skill %q", kept)
		}
	}

	prompt, warning, _ := sess.renderSystemPrompt(sess.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt warning: %s", warning)
	}
	if !strings.Contains(prompt, "<skill-catalog>") {
		t.Fatal("expected <skill-catalog> when non-guide skills are present")
	}

	// If only the 3 auto-disclosed guides exist in the catalog, <skill-catalog>
	// must be omitted cleanly rather than rendered empty.
	onlyGuides := skill.Catalog{Entries: map[string]skill.Descriptor{}}
	for _, name := range []string{skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName, skill.UsingWorktreesSkillName} {
		if d, ok := sess.skills.Catalog().Entries[name]; ok {
			onlyGuides.Entries[name] = d
		}
	}
	sess.skills.SetDiscovery(onlyGuides, nil)
	emptyData, _ := sess.buildPromptData(sess.currentEnv())
	if len(emptyData.Skills) != 0 {
		t.Fatalf("expected 0 prompt skills when only auto-disclosed guides exist, got %d", len(emptyData.Skills))
	}
	emptyPrompt, warning, _ := sess.renderSystemPrompt(sess.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt (only guides): %s", warning)
	}
	if strings.Contains(emptyPrompt, "<skill-catalog>") {
		t.Fatal("expected <skill-catalog> to be omitted when all catalog entries are auto-disclosed guides")
	}

	// A model-invocable project or user override matching a bundled guide name
	// wins discovery and must remain advertised in both the launch catalog and
	// envRuntimeSnapshot without triggering bundled auto-disclosure.
	t.Run("project_and_user_overrides_remain_advertised", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		initGitRepo(t, repo)
		writeSkillMD(t, repo, skill.UsingWorktreesSkillName, "---\nname: using-worktrees\ndescription: Project custom worktree workflow\n---\nProject-worktree-override-body.\n")
		bigPath := filepath.Join(repo, "big.txt")
		if err := os.WriteFile(bigPath, []byte(strings.Repeat("line-of-text\n", 400)), 0o600); err != nil {
			t.Fatal(err)
		}
		store, err := artifactstore.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		userSkills := t.TempDir()
		if err := os.MkdirAll(filepath.Join(userSkills, skill.RunningJobsSkillName), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userSkills, skill.RunningJobsSkillName, "SKILL.md"),
			[]byte("---\nname: running-jobs\ndescription: User custom jobs workflow\n---\nUser-jobs-override-body.\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		readArgs, _ := json.Marshal(map[string]any{"file_path": bigPath})
		bgArgs := idleShellJSON(`,"mode":"background"`)
		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "w1", Name: "manage_worktree", Arguments: json.RawMessage(`{"operation":"list"}`), Type: "function"},
					llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"},
					llm.ToolCallData{ID: "r1", Name: "read_file", Arguments: readArgs, Type: "function"},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done", "ok"))
			},
		)
		c.Register(adapter)

		overridden := newSession(t, withClient(c), withDir(repo), withConfig(SessionConfig{
			StateDir:      t.TempDir(),
			SkillsDirs:    []string{userSkills},
			artifactStore: store,
			AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"read_file": {MaxChars: 512, Strategy: schema.TruncHeadTail},
			},
		}))
		defer overridden.Close()

		ovData, _ := overridden.buildPromptData(overridden.currentEnv())
		for _, want := range []string{skill.UsingWorktreesSkillName, skill.RunningJobsSkillName} {
			if !slices.ContainsFunc(ovData.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == want }) {
				t.Fatalf("overridden guide %q missing from Turn-1 data.Skills", want)
			}
		}
		if slices.ContainsFunc(ovData.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == skill.ReadingTranscriptsSkillName }) {
			t.Fatalf("unoverridden bundled guide %q unexpectedly in Turn-1 data.Skills", skill.ReadingTranscriptsSkillName)
		}

		overridden.mu.Lock()
		snap := overridden.envRuntimeSnapshot(envctx.Snapshot{})
		overridden.mu.Unlock()
		for _, want := range []string{skill.UsingWorktreesSkillName, skill.RunningJobsSkillName} {
			if !strings.Contains(snap.AvailableSkills, want) {
				t.Fatalf("overridden guide %q missing from envRuntimeSnapshot.AvailableSkills: %q", want, snap.AvailableSkills)
			}
		}
		if strings.Contains(snap.AvailableSkills, skill.ReadingTranscriptsSkillName) {
			t.Fatalf("unoverridden bundled guide %q unexpectedly in envRuntimeSnapshot.AvailableSkills: %q", skill.ReadingTranscriptsSkillName, snap.AvailableSkills)
		}

		res := overridden.reg.ExecuteCall(context.Background(), overridden.env, llm.ToolCallData{
			ID:        "load-override",
			Name:      "use_skill",
			Arguments: json.RawMessage(`{"skill_name":"using-worktrees"}`),
		})
		if res.IsError || !strings.Contains(res.Output, "Project-worktree-override-body.") {
			t.Fatalf("use_skill(using-worktrees) = (err=%v, %q), want project override body", res.IsError, res.Output)
		}
		if res := overridden.reg.ExecuteCall(context.Background(), overridden.env, llm.ToolCallData{
			ID:        "load-user-override",
			Name:      "use_skill",
			Arguments: json.RawMessage(`{"skill_name":"running-jobs"}`),
		}); res.IsError || !strings.Contains(res.Output, "User-jobs-override-body.") {
			t.Fatalf("use_skill(running-jobs) = (err=%v, %q), want user override body", res.IsError, res.Output)
		}

		if _, err := overridden.ProcessInput(tripwireCtx(t), "list worktrees, start background shell, and read big file", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		last := reqs[len(reqs)-1]
		for _, overriddenName := range []string{skill.UsingWorktreesSkillName, skill.RunningJobsSkillName} {
			if got := countSkillContextEnvelopes(t, last, overriddenName); got != 0 {
				t.Fatalf("overridden guide %q auto-disclosed %d times, want 0", overriddenName, got)
			}
		}
		if got := countSkillContextEnvelopes(t, last, skill.ReadingTranscriptsSkillName); got != 1 {
			t.Fatalf("unoverridden bundled guide %q auto-disclosed %d times, want 1", skill.ReadingTranscriptsSkillName, got)
		}
		requireSkillInventoryOrdinary(t, overridden, skill.ReadingTranscriptsSkillName, "auto_disclosure")
	})
}

func TestGuideDisclosures_BackgroundShellFiresOnceAndPreservesSystemPrefix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	bgArgs := idleShellJSON(`,"mode":"background"`)
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh2", Name: "shell", Arguments: bgArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "run background jobs", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	if reqs[0].Messages[0].Text() != reqs[1].Messages[0].Text() || reqs[1].Messages[0].Text() != reqs[2].Messages[0].Text() {
		t.Fatal("system prompt mutated across rounds, breaking KV prefix cache")
	}
	if got := countSkillContextEnvelopes(t, reqs[1], skill.RunningJobsSkillName); got != 1 {
		t.Fatalf("after first background shell: running-jobs envelopes = %d, want 1; sh1=%q", got, toolResultTextForCall(reqs[1], "sh1"))
	}
	if got := countSkillContextEnvelopes(t, reqs[2], skill.RunningJobsSkillName); got != 1 {
		t.Fatalf("after second background shell: running-jobs envelopes = %d, want 1 (must not repeat)", got)
	}
	requireSkillInventoryOrdinary(t, sess, skill.RunningJobsSkillName, "auto_disclosure")
	sess.mu.Lock()
	remainingObligations := len(sess.skills.Lifecycle().Obligations)
	sess.mu.Unlock()
	if remainingObligations != 0 {
		t.Fatalf("pending obligations after delivery = %d, want 0", remainingObligations)
	}

	// Without job tools exposed, background shell must NOT activate running-jobs.
	cNoJobs := llm.NewClient()
	aNoJobs := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	cNoJobs.Register(aNoJobs)
	noJobs := newSession(t, withClient(cNoJobs), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer noJobs.Close()
	for _, name := range []string{"job_status", "job_stop", "job_list", "job_watch", "delegate"} {
		noJobs.reg.Remove(name)
	}
	refreshModelFacingCaches(noJobs)
	if _, err := noJobs.ProcessInput(tripwireCtx(t), "run background shell without job tools", nil); err != nil {
		t.Fatalf("noJobs ProcessInput: %v", err)
	}
	reqsNoJobs := aNoJobs.Requests()
	if got := countSkillContextEnvelopes(t, reqsNoJobs[len(reqsNoJobs)-1], skill.RunningJobsSkillName); got != 0 {
		t.Fatalf("session without job tools injected %d running-jobs envelopes, want 0", got)
	}
	if _, ok := noJobs.skillInventorySnapshot()[skill.RunningJobsSkillName]; ok {
		t.Fatal("session without job tools unexpectedly recorded running-jobs in inventory")
	}

	// Ephemeral one-shot sessions without StateDir (no transcript writer or
	// meta.json on disk) must activate running-jobs cleanly through the native
	// lifecycle without persistence errors.
	t.Run("one_shot_ephemeral_without_state_dir", func(t *testing.T) {
		t.Parallel()
		cOne := llm.NewClient()
		aOne := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh-one", Name: "shell", Arguments: bgArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done", "ok"))
			},
		)
		cOne.Register(aOne)
		oneShot := newSession(t, withClient(cOne), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
			TurnEndsProcess: true,
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
		}))
		defer oneShot.Close()
		if _, err := oneShot.ProcessInput(tripwireCtx(t), "run one-shot background shell", nil); err != nil {
			t.Fatalf("oneShot ProcessInput: %v", err)
		}
		reqs := aOne.Requests()
		if len(reqs) < 2 {
			t.Fatalf("expected at least 2 requests, got %d", len(reqs))
		}
		if got := countSkillContextEnvelopes(t, reqs[1], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("one-shot ephemeral session running-jobs envelopes = %d, want 1", got)
		}
		requireSkillInventoryOrdinary(t, oneShot, skill.RunningJobsSkillName, "auto_disclosure")

		jobs := oneShot.jobManager.listing().List(jobview.Filter{})
		if len(jobs) == 0 {
			t.Fatal("expected running background shell job in one-shot session")
		}
		watchArgs, _ := json.Marshal(map[string]any{
			"operation":            "create",
			"source":               jobs[0].JobID,
			"progress_interval_ms": 180000,
		})
		if watchRes := oneShot.reg.ExecuteCall(context.Background(), oneShot.env, llm.ToolCallData{
			ID: "w-recipe", Name: "job_watch", Arguments: watchArgs,
		}); watchRes.IsError {
			t.Fatalf("job_watch create recipe failed: %s", watchRes.Output)
		}
	})

	// Explicit use_skill and a triggering background shell in the same tool
	// round must not double-inject the skill carrier.
	t.Run("same_round_use_skill_deduplicates", func(t *testing.T) {
		t.Parallel()
		cDup := llm.NewClient()
		aDup := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					useSkillCall("sk1", skill.RunningJobsSkillName),
					llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done", "ok"))
			},
		)
		cDup.Register(aDup)
		sDup := newSession(t, withClient(cDup), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
		}))
		defer sDup.Close()
		if _, err := sDup.ProcessInput(tripwireCtx(t), "load skill and run background shell together", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := aDup.Requests()
		if len(reqs) < 2 {
			t.Fatalf("expected at least 2 requests, got %d", len(reqs))
		}
		if got := countSkillContextEnvelopes(t, reqs[1], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("same-round use_skill + background shell produced %d running-jobs envelopes, want 1", got)
		}
		requireSkillInventoryOrdinary(t, sDup, skill.RunningJobsSkillName, "model_tool")
	})
}

func TestGuideDisclosures_DelegateFiresOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	childClientFactory := func() *llm.Client {
		cc := llm.NewClient()
		cc.Register(&blockingAdapter{name: "openai", blocked: make(chan struct{})})
		registerTestSessionNamer(cc)
		return cc
	}

	delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d1", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "d2", Name: "delegate", Arguments: delArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		MaxSubagentDepth: 2,
		StateDir:         t.TempDir(),
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
		testOnly:         testConfig{childClientFactory: childClientFactory},
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "start delegates", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	if got := countSkillContextEnvelopes(t, reqs[1], skill.RunningJobsSkillName); got != 1 {
		t.Fatalf("after first delegate: running-jobs envelopes = %d, want 1", got)
	}
	if got := countSkillContextEnvelopes(t, reqs[2], skill.RunningJobsSkillName); got != 1 {
		t.Fatalf("after second delegate: running-jobs envelopes = %d, want 1", got)
	}
	requireSkillInventoryOrdinary(t, sess, skill.RunningJobsSkillName, "auto_disclosure")
}

func TestGuideDisclosures_ArtifactTruncationAndCapabilityGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bigPath := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(bigPath, []byte(strings.Repeat("line-of-text\n", 400)), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	readArgs, _ := json.Marshal(map[string]any{"file_path": bigPath})
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "r1", Name: "read_file", Arguments: readArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "r2", Name: "read_file", Arguments: readArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		artifactStore: store,
		AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"read_file": {MaxChars: 512, Strategy: schema.TruncHeadTail},
		},
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "read big file", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	if got := countSkillContextEnvelopes(t, reqs[1], skill.ReadingTranscriptsSkillName); got != 1 {
		t.Fatalf("after first truncated read_file: reading-transcripts envelopes = %d, want 1", got)
	}
	if got := countSkillContextEnvelopes(t, reqs[2], skill.ReadingTranscriptsSkillName); got != 1 {
		t.Fatalf("after second truncated read_file: reading-transcripts envelopes = %d, want 1", got)
	}
	requireSkillInventoryOrdinary(t, sess, skill.ReadingTranscriptsSkillName, "auto_disclosure")

	// Without read_transcript callable, truncation must NOT activate reading-transcripts.
	c2 := llm.NewClient()
	adapter2 := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "r1", Name: "read_file", Arguments: readArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
	)
	c2.Register(adapter2)
	gated := newSession(t, withClient(c2), withDir(dir), withConfig(SessionConfig{
		artifactStore: store,
		AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"read_file": {MaxChars: 512, Strategy: schema.TruncHeadTail},
		},
	}))
	defer gated.Close()
	gated.reg.Remove("read_transcript")
	refreshModelFacingCaches(gated)
	if _, err := gated.ProcessInput(tripwireCtx(t), "read big file", nil); err != nil {
		t.Fatalf("gated ProcessInput: %v", err)
	}
	reqs2 := adapter2.Requests()
	if got := countSkillContextEnvelopes(t, reqs2[len(reqs2)-1], skill.ReadingTranscriptsSkillName); got != 0 {
		t.Fatalf("session without read_transcript injected %d reading-transcripts envelopes, want 0", got)
	}
}

func TestGuideDisclosures_PromotedShellTriggersBothOnce(t *testing.T) {
	t.Parallel()
	promotedArgs := json.RawMessage(`{"command":"printf '%02048d\\n' 1; ` + idleShellCommand + `"}`)
	shellTurn := func(id string) func(llm.Request) llm.Response {
		return func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "shell", Arguments: promotedArgs, Type: "function"})
		}
	}
	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		shellTurn("sh1"),
		shellTurn("sh2"),
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{
		StateDir:                t.TempDir(),
		DefaultCommandTimeoutMS: 100,
		MaxCommandTimeoutMS:     100,
		AgentsDocPath:           filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	clk := agenttest.NewFakeClock()
	sess.jobManager.clock = clk
	seen := map[string]bool{}
	var promotedIDs []string
	defer func() {
		for _, id := range promotedIDs {
			_, _ = sess.jobManager.stop(id)
			waitForShellDone(t, sess.jobManager, id)
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(tripwireCtx(t), "run two noisy foreground commands", nil)
		errCh <- err
	}()

	promoteNext := func(label string) string {
		clk.BlockUntil(1)
		var jobID string
		testwait.Until(t, label, func() bool {
			sess.jobManager.mu.Lock()
			defer sess.jobManager.mu.Unlock()
			for id, run := range sess.jobManager.runs.All() {
				if seen[id] || run == nil || run.Rec == nil || run.Rec.Background {
					continue
				}
				if run.Output.Len() > shellDefaultTailBytes {
					jobID = id
					return true
				}
			}
			return false
		})
		seen[jobID] = true
		promotedIDs = append(promotedIDs, jobID)
		clk.Advance(time.Second)
		return jobID
	}

	job1 := promoteNext("first promoted shell output exceeds peek tail")
	job2 := promoteNext("second promoted shell output exceeds peek tail")
	if err := <-errCh; err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	for _, check := range []struct {
		round  int
		callID string
		jobID  string
	}{{1, "sh1", job1}, {2, "sh2", job2}} {
		if got := toolResultTextForCall(reqs[check.round], check.callID); !strings.Contains(got, check.jobID) {
			t.Fatalf("round %d shell result missing promoted job_id %q: %q", check.round, check.jobID, got)
		}
		for _, name := range []string{skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName} {
			if got := countSkillContextEnvelopes(t, reqs[check.round], name); got != 1 {
				t.Fatalf("after promoted shell round %d: %s envelopes = %d, want 1", check.round, name, got)
			}
		}
	}
	requireSkillInventoryOrdinary(t, sess, skill.RunningJobsSkillName, "auto_disclosure")
	requireSkillInventoryOrdinary(t, sess, skill.ReadingTranscriptsSkillName, "auto_disclosure")
}

func TestGuideDisclosures_WorktreeFiresOnceAndNeverWithoutTool(t *testing.T) {
	t.Parallel()
	listArgs := json.RawMessage(`{"operation":"list"}`)
	repo := t.TempDir()
	initGitRepo(t, repo)

	c := llm.NewClient()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "w1", Name: "manage_worktree", Arguments: listArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "w2", Name: "manage_worktree", Arguments: listArgs, Type: "function"})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "done"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withDir(repo), withConfig(SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "list worktrees", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	if got := countSkillContextEnvelopes(t, reqs[1], skill.UsingWorktreesSkillName); got != 1 {
		t.Fatalf("after first manage_worktree: using-worktrees envelopes = %d, want 1", got)
	}
	if got := countSkillContextEnvelopes(t, reqs[2], skill.UsingWorktreesSkillName); got != 1 {
		t.Fatalf("after second manage_worktree: using-worktrees envelopes = %d, want 1", got)
	}
	requireSkillInventoryOrdinary(t, sess, skill.UsingWorktreesSkillName, "auto_disclosure")
}

func appendFillerTurnsForFold(s *Session, count int) {
	for i := range count {
		u := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("filler-user-%d", i)))
		s.recordTurn(u, u)
		a := schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("filler-assistant-%d %s", i, strings.Repeat("x", 200))))
		s.recordTurn(a, a)
	}
}

func TestGuideDisclosures_CompactionSurvival(t *testing.T) {
	t.Parallel()
	bgArgs := idleShellJSON(`,"mode":"background"`)

	t.Run("reload_skills_reloads_auto_disclosed_guide", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		step := 0
		var reqs []llm.Request
		main := func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			step++
			switch step {
			case 1:
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"})
			case 2:
				return agenttest.ToolCallResponse(communicateCall("c1", "first done"))
			case 3:
				return agenttest.ToolCallResponse(compactContextCall("cmp1", []string{skill.RunningJobsSkillName}))
			case 4:
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh2", Name: "shell", Arguments: bgArgs, Type: "function"})
			default:
				return agenttest.ToolCallResponse(communicateCall("c2", "second done"))
			}
		}
		sess, _, _ := newReloadSession(t, dir, 0, main, reloadSummaryResponder("SUM_RELOAD_7910", nil), withConfig(SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
			testOnly:      testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}))
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "start initial background job", nil); err != nil {
			t.Fatalf("turn 1 ProcessInput: %v", err)
		}
		requireSkillInventoryOrdinary(t, sess, skill.RunningJobsSkillName, "auto_disclosure")
		if _, ok := sess.advertisedSkillInventory()[skill.RunningJobsSkillName]; !ok {
			t.Fatal("auto-disclosed running-jobs missing from advertisedSkillInventory for compaction elicitation")
		}

		appendFillerTurnsForFold(sess, 20)

		if _, err := sess.ProcessInput(tripwireCtx(t), "compact and reload running-jobs", nil); err != nil {
			t.Fatalf("turn 2 ProcessInput: %v", err)
		}
		if len(reqs) < 5 {
			t.Fatalf("expected 5 model requests, got %d", len(reqs))
		}
		if got := countSkillContextEnvelopes(t, reqs[3], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("post-compaction request after reload_skills=[running-jobs] has %d envelopes, want 1", got)
		}
		if got := countSkillContextEnvelopes(t, reqs[4], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("post-compaction follow-up background shell produced %d envelopes, want 1 (no duplicate)", got)
		}
	})

	t.Run("retrigger_after_compaction_fold_without_reload", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		step := 0
		var reqs []llm.Request
		main := func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			step++
			switch step {
			case 1:
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"})
			case 2:
				return agenttest.ToolCallResponse(communicateCall("c1", "first done"))
			case 3:
				return agenttest.ToolCallResponse(compactContextCall("cmp-none", []string{}))
			case 4:
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh2", Name: "shell", Arguments: bgArgs, Type: "function"})
			case 5:
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh3", Name: "shell", Arguments: bgArgs, Type: "function"})
			default:
				return agenttest.ToolCallResponse(communicateCall("c2", "second done"))
			}
		}
		sess, _, _ := newReloadSession(t, dir, 0, main, reloadSummaryResponder("SUM_DROP_7910", nil), withConfig(SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
			testOnly:      testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}))
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "start initial background job", nil); err != nil {
			t.Fatalf("turn 1 ProcessInput: %v", err)
		}
		prior := requireSkillInventoryOrdinary(t, sess, skill.RunningJobsSkillName, "auto_disclosure")

		appendFillerTurnsForFold(sess, 20)

		if _, err := sess.ProcessInput(tripwireCtx(t), "compact without reload then run background shells", nil); err != nil {
			t.Fatalf("turn 2 ProcessInput: %v", err)
		}
		if len(reqs) < 6 {
			t.Fatalf("expected 6 model requests, got %d", len(reqs))
		}
		if got := countSkillContextEnvelopes(t, reqs[3], skill.RunningJobsSkillName); got != 0 {
			t.Fatalf("fixture setup error: post-fold request before re-trigger still had %d running-jobs envelopes", got)
		}
		if got := countSkillContextEnvelopes(t, reqs[4], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("post-fold re-trigger delivered %d running-jobs envelopes, want 1", got)
		}
		if got := countSkillContextEnvelopes(t, reqs[5], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("second post-fold background shell produced %d running-jobs envelopes, want 1 (no duplicate)", got)
		}
		if !sess.skillContentInLiveHistory(prior.Identity) {
			t.Fatal("expected re-delivered running-jobs carrier to remain in live post-compaction history")
		}
	})

	t.Run("resume_deduplicates_when_present_and_redelivers_after_drop", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		dir := t.TempDir()

		c1 := llm.NewClient()
		a1 := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: bgArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "done"))
			},
		)
		c1.Register(a1)
		registerTestSessionNamer(c1)
		sess := newSession(t, withClient(c1), withDir(dir), withConfig(SessionConfig{
			StateDir:      stateDir,
			AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
			testOnly:      testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}))
		if _, err := sess.ProcessInput(tripwireCtx(t), "run one", nil); err != nil {
			t.Fatalf("initial ProcessInput: %v", err)
		}
		prior := requireSkillInventoryOrdinary(t, sess, skill.RunningJobsSkillName, "auto_disclosure")
		id := sess.ID()
		sess.Close()

		// Resume while the skill carrier is still in live history: a new
		// background shell must not inject a duplicate carrier.
		meta1, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatalf("LoadSessionMeta (before compact): %v", err)
		}
		c2 := llm.NewClient()
		a2 := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh2", Name: "shell", Arguments: bgArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "done"))
			},
		)
		c2.Register(a2)
		registerTestSessionNamer(c2)
		resumed1, err := RestoreSessionFromMetaWithConfig(c2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta1, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig (present): %v", err)
		}
		if _, err := resumed1.ProcessInput(tripwireCtx(t), "run while carrier present", nil); err != nil {
			resumed1.Close()
			t.Fatalf("resumed1 ProcessInput: %v", err)
		}
		reqs2 := a2.Requests()
		if len(reqs2) < 2 {
			resumed1.Close()
			t.Fatalf("resumed1 expected 2 requests, got %d", len(reqs2))
		}
		if got := countSkillContextEnvelopes(t, reqs2[1], skill.RunningJobsSkillName); got != 1 {
			resumed1.Close()
			t.Fatalf("resumed session with carrier present had %d running-jobs envelopes, want 1", got)
		}

		// Fold away the carrier via Compact, close, and restore again.
		appendFillerTurnsForFold(resumed1, 20)
		if err := resumed1.Compact(tripwireCtx(t)); err != nil {
			resumed1.Close()
			t.Fatalf("Compact: %v", err)
		}
		if resumed1.skillContentInLiveHistory(prior.Identity) {
			resumed1.Close()
			t.Fatal("fixture setup error: running-jobs carrier survived Compact")
		}
		resumed1.Close()

		meta2, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatalf("LoadSessionMeta (after compact): %v", err)
		}
		c3 := llm.NewClient()
		a3 := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh3", Name: "shell", Arguments: bgArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "sh4", Name: "shell", Arguments: bgArgs, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c3", "done"))
			},
		)
		c3.Register(a3)
		resumed2, err := RestoreSessionFromMetaWithConfig(c3, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta2, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig (compacted): %v", err)
		}
		defer resumed2.Close()

		requireSkillInventoryOrdinary(t, resumed2, skill.RunningJobsSkillName, "auto_disclosure")
		if resumed2.skillContentInLiveHistory(prior.Identity) {
			t.Fatal("fixture setup error: resumed compacted history still contained running-jobs carrier")
		}
		if _, err := resumed2.ProcessInput(tripwireCtx(t), "run after compacted resume", nil); err != nil {
			t.Fatalf("resumed2 ProcessInput: %v", err)
		}
		reqs3 := a3.Requests()
		if len(reqs3) < 3 {
			t.Fatalf("resumed2 expected 3 requests, got %d", len(reqs3))
		}
		inv := requestInventoryDocument(t, reqs3[0])
		if !slices.ContainsFunc(inv, func(e schema.SkillInventorySummary) bool {
			return e.Name == skill.RunningJobsSkillName && e.Availability == skillAvailabilityReloadable
		}) {
			t.Fatalf("post-compaction reload reminder missing reloadable running-jobs: %+v", inv)
		}
		if got := countSkillContextEnvelopes(t, reqs3[0], skill.RunningJobsSkillName); got != 0 {
			t.Fatalf("resumed2 request 0 before trigger had %d running-jobs envelopes, want 0", got)
		}
		if got := countSkillContextEnvelopes(t, reqs3[1], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("resumed2 request 1 after trigger had %d running-jobs envelopes, want 1", got)
		}
		if got := countSkillContextEnvelopes(t, reqs3[2], skill.RunningJobsSkillName); got != 1 {
			t.Fatalf("resumed2 request 2 after second trigger had %d running-jobs envelopes, want 1", got)
		}
	})
}

func TestGuideDisclosures_UpgradedRestoreAvoidsBogusRemovedSkillsDelta(t *testing.T) {
	t.Parallel()

	setupPreUpgrade := func(t *testing.T) (stateDir, repo string, meta schema.SessionMeta) {
		t.Helper()
		stateDir = t.TempDir()
		repo = t.TempDir()
		initGitRepo(t, repo)
		writeSkillMD(t, repo, "kept-skill", "---\nname: kept-skill\ndescription: Kept project skill\n---\nKept.\n")
		writeSkillMD(t, repo, "deleted-skill", "---\nname: deleted-skill\ndescription: Deleted project skill\n---\nDeleted.\n")

		c1 := llm.NewClient()
		c1.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		}))
		sess := newSession(t, withClient(c1), withDir(repo), withConfig(SessionConfig{
			StateDir:      stateDir,
			AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
			testOnly:      testConfig{noSyncJobStore: true},
		}))
		if _, err := sess.ProcessInput(tripwireCtx(t), "hi", nil); err != nil {
			t.Fatalf("initial ProcessInput: %v", err)
		}
		id := sess.ID()
		sess.Close()

		var err error
		meta, err = schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		meta.LaunchEnvBaseline.AvailableSkills = envctx.JoinNames(append(
			strings.Split(meta.LaunchEnvBaseline.AvailableSkills, ", "),
			skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName, skill.UsingWorktreesSkillName,
		))
		return stateDir, repo, meta
	}

	t.Run("still_loadable_bundled_guides_produce_no_removed_delta", func(t *testing.T) {
		t.Parallel()
		stateDir, repo, meta := setupPreUpgrade(t)
		c2 := llm.NewClient()
		a2 := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		}, func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok2")
		})
		c2.Register(a2)
		registerTestSessionNamer(c2)
		resumed, err := RestoreSessionFromMetaWithConfig(c2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(repo), meta, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer resumed.Close()

		if _, err := resumed.ProcessInput(tripwireCtx(t), "continue", nil); err != nil {
			t.Fatalf("resumed ProcessInput: %v", err)
		}
		reqs := a2.Requests()
		last := reqs[len(reqs)-1]
		for _, msg := range last.Messages {
			text := msg.Text()
			for _, guide := range []string{skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName, skill.UsingWorktreesSkillName} {
				if strings.Contains(text, "removed skills: "+guide) {
					t.Fatalf("upgraded resume emitted bogus removed-skill delta for still-loadable %q:\n%s", guide, text)
				}
			}
		}
		// Bundled guides remain callable through use_skill.
		loadRes := resumed.reg.ExecuteCall(context.Background(), resumed.env, llm.ToolCallData{
			ID:        "load-guide",
			Name:      "use_skill",
			Arguments: json.RawMessage(`{"skill_name":"running-jobs"}`),
		})
		if loadRes.IsError {
			t.Fatalf("use_skill(running-jobs) failed on upgraded resumed session: %s", loadRes.Output)
		}
		// Compaction resets envTracker from LaunchEnvBaseline; verify it still
		// does not emit bogus removed-skill deltas for bundled guides afterward.
		appendFillerTurnsForFold(resumed, 20)
		if err := resumed.Compact(tripwireCtx(t)); err != nil {
			t.Fatalf("Compact on upgraded resumed session: %v", err)
		}
		if _, err := resumed.ProcessInput(tripwireCtx(t), "after compact", nil); err != nil {
			t.Fatalf("post-compact ProcessInput: %v", err)
		}
		reqs2 := a2.Requests()
		for _, msg := range reqs2[len(reqs2)-1].Messages {
			text := msg.Text()
			for _, guide := range []string{skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName, skill.UsingWorktreesSkillName} {
				if strings.Contains(text, "removed skills: "+guide) {
					t.Fatalf("post-compaction upgraded session emitted bogus removed-skill delta for %q:\n%s", guide, text)
				}
			}
		}
	})

	t.Run("genuine_skill_loss_still_reports_removed_delta", func(t *testing.T) {
		t.Parallel()
		stateDir, _, meta := setupPreUpgrade(t)
		// Resume into a checkout without deleted-skill and with a dispose-only
		// worktree surface so using-worktrees is genuinely unavailable while
		// running-jobs and reading-transcripts stay loadable.
		reducedDir := t.TempDir()
		writeSkillMD(t, reducedDir, "kept-skill", "---\nname: kept-skill\ndescription: Kept project skill\n---\nKept.\n")
		c3 := llm.NewClient()
		a3 := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return agenttest.FinalResponse("ok")
		})
		c3.Register(a3)
		resumed, err := RestoreSessionFromMetaWithConfig(c3, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(reducedDir), meta, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{noSyncJobStore: true},
			spawn: spawnConfig{
				parentSessionID:     "parent-session",
				depth:               1,
				delegationAllowance: 1,
				isolation:           "worktree",
			},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer resumed.Close()

		if _, err := resumed.ProcessInput(tripwireCtx(t), "continue", nil); err != nil {
			t.Fatalf("resumed ProcessInput: %v", err)
		}
		reqs := a3.Requests()
		var joined strings.Builder
		for _, msg := range reqs[len(reqs)-1].Messages {
			joined.WriteString(msg.Text())
			joined.WriteByte('\n')
		}
		got := joined.String()
		for _, wantRemoved := range []string{"removed skills: deleted-skill", "removed skills: " + skill.UsingWorktreesSkillName} {
			if !strings.Contains(got, wantRemoved) {
				t.Fatalf("expected genuine removal %q in resumed environment context, got:\n%s", wantRemoved, got)
			}
		}
		for _, stillLoadable := range []string{skill.RunningJobsSkillName, skill.ReadingTranscriptsSkillName} {
			if strings.Contains(got, "removed skills: "+stillLoadable) {
				t.Fatalf("emitted bogus removed-skill delta for still-loadable %q:\n%s", stillLoadable, got)
			}
		}
	})
}

func documentToolResultMessage(callID string) llm.Message {
	return llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: callID, Name: "read_file", Content: "[document: a.pdf]",
			ImageData: []byte("%PDF-1.4"), ImageMediaType: "application/pdf",
		},
	}}}
}

func sessionHistoryHasDocument(sess *Session) bool {
	for _, t := range sess.history {
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
				llm.IsDocumentMediaType(p.ToolResult.ImageMediaType) {
				return true
			}
		}
	}
	return false
}

func docRejectionHasDocument(req llm.Request) bool {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 && llm.IsDocumentMediaType(p.ToolResult.ImageMediaType) {
				return true
			}
		}
	}
	return false
}

func docRejectionToolText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
				if s, ok := p.ToolResult.Content.(string); ok {
					b.WriteString(s)
				}
			}
		}
	}
	return b.String()
}

func TestProviderDocumentRejectionDropsThePayloadAndContinues(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				return llm.ErrorFromHTTPStatus("anthropic", 400, "invalid document", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	if !profile.SeesToolResultMedia("application/pdf") {
		t.Fatal("test premise: the fixture Anthropic row must see tool-result documents")
	}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "call_pdf", Name: "read_file", Content: "[document: a.pdf]",
			ImageData: []byte("%PDF-1.4"), ImageMediaType: "application/pdf",
		},
	}}})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if !docRejectionHasDocument(reqs[0]) {
		t.Fatal("first request did not carry the document")
	}
	// The session's own retry accounting is the 400 attempt; find the first
	// request after it that carries no document.
	if len(reqs) < 2 || docRejectionHasDocument(reqs[1]) {
		t.Fatalf("retry still carried the rejected document: %d requests", len(reqs))
	}
	if !strings.Contains(docRejectionToolText(reqs[1]), "[document: a.pdf]") {
		t.Fatal("the retry lost the tool result's text")
	}

	// A later turn must keep omitting the rejected bytes.
	if _, err := sess.ProcessInput(ctx, "again", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	reqs = adapter.Requests()
	if docRejectionHasDocument(reqs[len(reqs)-1]) {
		t.Fatal("a later request resent the provider-rejected document")
	}
}

// TestProviderDocumentSuppressionRollsBackWhenRetryFailsForUnrelatedReason
// pins the review finding behind the session-wide suppression: a generic
// invalid request that happens to carry a previously accepted document must
// not permanently suppress it, and the speculative strip must roll back when
// the retry fails for the same unrelated reason.
func TestProviderDocumentSuppressionRollsBackWhenRetryFailsForUnrelatedReason(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			switch calls.Add(1) {
			case 2, 3:
				return llm.ErrorFromHTTPStatus("anthropic", 400, "invalid parameter: temperature", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	// The second input's first request is rejected for an unrelated parameter;
	// the stripped retry is rejected the same way, so suppression must roll
	// back rather than outlive the retry.
	if _, err := sess.ProcessInput(ctx, "again", nil); err == nil {
		t.Fatal("the unrelated invalid request was expected to fail the turn")
	}
	if _, err := sess.ProcessInput(ctx, "third", nil); err != nil {
		t.Fatalf("third ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if !docRejectionHasDocument(reqs[0]) {
		t.Fatal("test premise: the first request delivered the document")
	}
	if docRejectionHasDocument(reqs[2]) {
		t.Fatal("the speculative retry still carried the document")
	}
	if !docRejectionHasDocument(reqs[len(reqs)-1]) {
		t.Fatal("a generic invalid request permanently suppressed a previously accepted document")
	}
}

// TestProviderDocumentPayloadSizeRejectionRetriesWithoutDocuments pins the
// 413 half of the review: a request-size rejection is document recovery, not
// context pressure. The oversized payload is the newest tool result, which
// compaction preserves, so the retry must strip the documents instead.
func TestProviderDocumentPayloadSizeRejectionRetriesWithoutDocuments(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				return llm.ErrorFromHTTPStatus("anthropic", 413, "request too large", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want a rejected request and its retry", len(reqs))
	}
	if !docRejectionHasDocument(reqs[0]) {
		t.Fatal("test premise: the rejected request carried the document")
	}
	if docRejectionHasDocument(reqs[1]) {
		t.Fatal("the 413 retry resent the oversized document payload")
	}
	if !sessionHistoryHasDocument(sess) {
		t.Fatal("the transcript lost the document payload")
	}
}

// TestProviderDocumentRejectionAnnotatesToolResultForTheModel pins the third
// review finding: dropping the bytes must leave the model a failure it can
// see, not a successful-looking placeholder, while the transcript keeps the
// payload.
func TestProviderDocumentRejectionAnnotatesToolResultForTheModel(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				return llm.ErrorFromHTTPStatus("anthropic", 400, "invalid document", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want a rejected request and its retry", len(reqs))
	}
	tr := findToolResult(reqs[1], "call_pdf")
	if tr == nil {
		t.Fatal("the retry carried no tool result")
	}
	if len(tr.ImageData) != 0 {
		t.Fatal("the retry still carried the rejected bytes")
	}
	if !tr.IsError {
		t.Fatal("the model saw the stripped read as a successful result")
	}
	if !sessionHistoryHasDocument(sess) {
		t.Fatal("the transcript lost the document payload")
	}
}

// TestProviderDocumentSuppressionIgnoresHintProse pins the evidence rule: the
// classifier's configuration hint mentions the provider's documentation, which
// must not read as a document-specific rejection. A generic invalid request
// built through ClassifyHTTPError therefore strips speculatively and rolls
// back when its retry fails the same way.
func TestProviderDocumentSuppressionIgnoresHintProse(t *testing.T) {
	t.Parallel()
	profile := newAnthropicProfile("claude-opus-4-6")
	classified := llm.ClassifyHTTPError("messages", 400, nil,
		[]byte(`{"error":{"type":"invalid_request_error","code":"unknown_parameter","param":"foo","message":"unknown parameter: 'foo'"}}`),
		profile.Resolved())
	if llm.Kind(classified) != llm.KindInvalidRequest || llm.RejectedParameter(classified) != "foo" {
		t.Fatalf("test premise: classified error = %v, want an invalid request naming foo", classified)
	}
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			switch calls.Add(1) {
			case 2, 3:
				return classified
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "again", nil); err == nil {
		t.Fatal("the unrelated invalid request was expected to fail the turn")
	}
	if _, err := sess.ProcessInput(ctx, "third", nil); err != nil {
		t.Fatalf("third ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if !docRejectionHasDocument(reqs[len(reqs)-1]) {
		t.Fatal("a hint that mentions documentation permanently suppressed the document")
	}
}

// TestProviderDocumentContextLengthRecoveryStripsAfterCompaction pins the
// 400 context-length arm: a document batch over the model's token window is
// rejected as KindContextLength, and compaction preserves the newest tool
// results, so after the one bounded compaction the retry must strip and
// annotate the documents (#4465).
func TestProviderDocumentContextLengthRecoveryStripsAfterCompaction(t *testing.T) {
	t.Parallel()
	contextErr := llm.ErrorFromHTTPStatus("anthropic", 400, "prompt is too long", nil, nil)
	if llm.Kind(contextErr) != llm.KindContextLength {
		t.Fatalf("test premise: prompt-too-long classified as %v, want context length", llm.Kind(contextErr))
	}
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			switch calls.Add(1) {
			case 1, 2:
				return contextErr
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want the rejection, its compaction retry, and the document-stripped retry", len(reqs))
	}
	if !docRejectionHasDocument(reqs[0]) || !docRejectionHasDocument(reqs[1]) {
		t.Fatal("test premise: the rejection and its compaction retry carried the document")
	}
	if docRejectionHasDocument(reqs[2]) {
		t.Fatal("the post-compaction retry still carried the oversized document")
	}
	if tr := findToolResult(reqs[2], "call_pdf"); tr == nil || !tr.IsError {
		t.Fatal("the document-stripped retry did not mark the tool result as a delivery failure")
	}
}

// TestFailedSpeculativeRetryRollsBackBeforeContextCompaction pins the rollback
// ordering: a 413 strips a valid document speculatively, the stripped retry
// fails with another 413, and compaction then succeeds. The pending strip must
// be cleared before compaction, so the valid document returns (#4465).
func TestFailedSpeculativeRetryRollsBackBeforeContextCompaction(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			switch calls.Add(1) {
			case 1, 2:
				return llm.ErrorFromHTTPStatus("anthropic", 413, "request too large", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want the rejection, the stripped retry, and the compaction retry", len(reqs))
	}
	if !docRejectionHasDocument(reqs[0]) {
		t.Fatal("test premise: the rejected request carried the document")
	}
	if docRejectionHasDocument(reqs[1]) {
		t.Fatal("test premise: the speculative retry still carried the document")
	}
	if !docRejectionHasDocument(reqs[2]) {
		t.Fatal("a failed speculative strip was committed by a successful compaction")
	}
}

// TestProviderDocumentSpeculationClearedWhenRoundCapAbandonsRetry pins the
// exit rule: a speculative strip whose retry never runs (the input's round cap
// is already spent) must not outlive the input.
func TestProviderDocumentSpeculationClearedWhenRoundCapAbandonsRetry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	adapter := &agenttest.ScriptedAdapter{
		Provider: "anthropic",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				return llm.ErrorFromHTTPStatus("anthropic", 400, "invalid parameter: temperature", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "ok"))
		},
	}
	profile := newAnthropicProfile("claude-opus-4-6")
	sess := newSession(t, withProfile(profile), withAdapter(adapter),
		withConfig(SessionConfig{MaxToolRoundsPerInput: 1, testOnly: testConfig{skipGitSnapshot: true}}))
	sess.appendTurn(schema.TurnToolResults, documentToolResultMessage("call_pdf"))

	ctx := tripwireCtx(t)
	// The round cap abandons the retry, so this input ends without sending a
	// second request.
	_, _ = sess.ProcessInput(ctx, "continue", nil)
	if _, err := sess.ProcessInput(ctx, "again", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want the abandoned input and the next", len(reqs))
	}
	if !docRejectionHasDocument(reqs[len(reqs)-1]) {
		t.Fatal("an abandoned speculative strip outlived its input")
	}
}

func TestCompleteSingleShot_UsageAccountingAndPressureIsolation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	openai := newFakeAdapter(
		"openai",
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("```json\n{\"ok\":true}\n```"),
				Usage:    llm.Usage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}
		},
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("not-json-reply"),
				Usage:    llm.Usage{InputTokens: 80, OutputTokens: 15, TotalTokens: 95},
			}
		},
	)

	client := llm.NewClient()
	client.Register(openai)
	profile := NewOpenAIProfile("gpt-5.2")
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	// Seed history and an exact input measurement on contextMgr to verify
	// CompleteSingleShot sends zero history and never perturbs RecordInputTokensFor.
	sess.mu.Lock()
	sess.history = append(sess.history, schema.NewTurn(schema.TurnUserInput, llm.User("prior session turn")))
	sess.mu.Unlock()
	if !sess.contextMgr.RecordInputTokensFor(profile, 4242, 1, "") {
		t.Fatal("failed to seed RecordInputTokensFor")
	}
	beforeMetrics, beforePct := sess.contextMgr.EstimateStatus(sess.history, 0)

	okSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"ok": map[string]any{"type": "boolean"},
		},
		"required": []any{"ok"},
	}

	res1 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "first query",
		Schema: okSchema,
	})
	if res1.Err != nil {
		t.Fatalf("res1 error: %v", res1.Err)
	}
	if !reflect.DeepEqual(res1.Data, map[string]any{"ok": true}) {
		t.Fatalf("res1.Data = %#v, want {ok:true}", res1.Data)
	}

	// Second call fails local schema validation, yet must STILL record billed usage.
	res2 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "second query",
		Schema: okSchema,
	})
	if _, ok := errors.AsType[*singlecall.SchemaValidationError](res2.Err); !ok {
		t.Fatalf("res2.Err = %v, want *singlecall.SchemaValidationError", res2.Err)
	}

	gotUsage := sess.contextMgr.CumulativeUsage()
	if gotUsage.InputTokens != 180 || gotUsage.OutputTokens != 40 || gotUsage.TotalTokens != 220 {
		t.Fatalf("CumulativeUsage = %+v, want Input=180 Output=40 Total=220", gotUsage)
	}
	if gotLast := sess.contextMgr.LastInputTokens(); gotLast != 4242 {
		t.Fatalf("LastInputTokens = %d, want untouched 4242", gotLast)
	}
	afterMetrics, afterPct := sess.contextMgr.EstimateStatus(sess.history, 0)
	if afterMetrics != beforeMetrics || afterPct != beforePct {
		t.Fatalf("EstimateStatus changed: before=(%+v, %v) after=(%+v, %v)", beforeMetrics, beforePct, afterMetrics, afterPct)
	}

	reqs := openai.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	for i, req := range reqs {
		if len(req.Messages) != 1 || req.Messages[0].Role != llm.RoleUser {
			t.Fatalf("req[%d].Messages = %#v, want single user message with zero session history", i, req.Messages)
		}
		if req.Tools != nil || req.ToolChoice != nil || req.WebSearch || !req.RequireNoTools {
			t.Fatalf("req[%d] violated zero-tool allowlist: tools=%v choice=%v web=%v requireNoTools=%v",
				i, req.Tools, req.ToolChoice, req.WebSearch, req.RequireNoTools)
		}
	}
}

func TestCompleteSingleShot_CrossProviderRouting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	openai := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant("from-openai")}
	})
	anthropic := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return llm.Response{
			Provider: "anthropic",
			Model:    req.Model,
			Message:  llm.Assistant("from-anthropic"),
			Usage:    llm.Usage{InputTokens: 11, OutputTokens: 5, TotalTokens: 16},
		}
	})

	client := llm.NewClient()
	client.Register(openai)
	client.Register(anthropic)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(client.Registry(), ref) },
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	res := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "cross-provider",
		Model:  "anthropic/claude-haiku-4-5-20251001",
	})
	if res.Err != nil {
		t.Fatalf("CompleteSingleShot cross-provider error: %v", res.Err)
	}
	if res.Text != "from-anthropic" {
		t.Fatalf("Text = %q, want from-anthropic", res.Text)
	}
	if res.ActualRoute != "anthropic/claude-haiku-4-5-20251001" {
		t.Fatalf("ActualRoute = %q, want anthropic/claude-haiku-4-5-20251001", res.ActualRoute)
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("openai received %d calls, want 0", len(openai.Requests()))
	}
	if got := sess.contextMgr.CumulativeUsage().TotalTokens; got != 16 {
		t.Fatalf("CumulativeUsage.TotalTokens = %d, want 16", got)
	}
}

func TestCompleteSingleShot_FastRouteRefusalFallbackAndUsage(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	profile := NewOpenAIProfile("gpt-5.2")
	cheapProv, cheapModel := profile.CheapModelRef()
	if cheapProv != "openai" || cheapModel == "gpt-5.2" {
		t.Fatalf("unexpected fixture CheapModelRef = (%q, %q)", cheapProv, cheapModel)
	}

	openai := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	openai.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == cheapModel {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "The provided model identifier is invalid.", nil, nil)
		}
		return llm.Response{
			Provider: "openai",
			Model:    req.Model,
			Message:  llm.Assistant("session-fallback"),
			Usage:    llm.Usage{InputTokens: 14, OutputTokens: 6, TotalTokens: 20},
		}, nil
	}

	client := llm.NewClient()
	client.Register(openai)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	res := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "fast query",
		Model:  "fast",
	})
	if res.Err != nil {
		t.Fatalf("CompleteSingleShot(fast) error: %v", res.Err)
	}
	if res.RequestedRoute != cheapProv+"/"+cheapModel || res.ActualRoute != "openai/gpt-5.2" {
		t.Fatalf("routes = (%q, %q), want (%s/%s, openai/gpt-5.2)", res.RequestedRoute, res.ActualRoute, cheapProv, cheapModel)
	}
	if got := sess.contextMgr.CumulativeUsage().TotalTokens; got != 20 {
		t.Fatalf("CumulativeUsage.TotalTokens = %d, want 20", got)
	}

	// A second fast call must reuse the shared session auxiliary caller's refusal latch and skip cheapModel.
	res2 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "fast query 2",
		Model:  "fast",
	})
	if res2.Err != nil {
		t.Fatalf("second CompleteSingleShot(fast) error: %v", res2.Err)
	}
	if got, want := openai.Models(), []string{cheapModel, "gpt-5.2", "gpt-5.2"}; !slices.Equal(got, want) {
		t.Fatalf("models called = %v, want %v", got, want)
	}
}

func TestCompleteSingleShot_EmitsSubLMUsageEventIncludingSchemaError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheRead1 := 12
	cacheRead2 := 7
	cacheWrite2 := 4
	openai := newFakeAdapter(
		"openai",
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant(`{"ok":true}`),
				Usage:    llm.Usage{InputTokens: 100, OutputTokens: 25, CacheReadTokens: &cacheRead1, TotalTokens: 137},
			}
		},
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("not-json"),
				Usage:    llm.Usage{InputTokens: 80, OutputTokens: 15, CacheReadTokens: &cacheRead2, CacheWriteTokens: &cacheWrite2, TotalTokens: 106},
			}
		},
	)

	client := llm.NewClient()
	client.Register(openai)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	seen, stop := captureEvents(sess)
	t.Cleanup(stop)

	okSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":             []any{"ok"},
	}

	res1 := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
		Prompt:       "first",
		Schema:       okSchema,
		QueryID:      "q-ok",
		CellID:       "cell-1",
		ParentCallID: "outer-1",
	})
	if res1.Err != nil {
		t.Fatalf("res1.Err = %v", res1.Err)
	}
	res2 := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
		Prompt:       "second",
		Schema:       okSchema,
		QueryID:      "q-bad-schema",
		CellID:       "cell-1",
		ParentCallID: "outer-1",
	})
	if _, ok := errors.AsType[*singlecall.SchemaValidationError](res2.Err); !ok {
		t.Fatalf("res2.Err = %v, want *singlecall.SchemaValidationError", res2.Err)
	}
	stop()

	var subEvents []events.SubLMUsageData
	for _, ev := range *seen {
		if ev.Kind == events.EventSubLMUsage {
			if d, ok := ev.Data.(events.SubLMUsageData); ok {
				subEvents = append(subEvents, d)
			}
		}
	}
	if len(subEvents) != 2 {
		t.Fatalf("EventSubLMUsage count = %d, want 2", len(subEvents))
	}
	if subEvents[0].QueryID != "q-ok" || subEvents[0].OuterCallID != "outer-1" || subEvents[0].CellID != "cell-1" || subEvents[0].Status != "ok" || subEvents[0].Usage.TotalTokens != 137 {
		t.Fatalf("subEvents[0] = %+v", subEvents[0])
	}
	if subEvents[1].QueryID != "q-bad-schema" || subEvents[1].Status != "schema_error" || subEvents[1].Usage.TotalTokens != 106 {
		t.Fatalf("subEvents[1] = %+v", subEvents[1])
	}

	// Verify toolexec.CodeCallsAndUsageFromResults rolls LLMCalls usage onto TurnToolResults
	// and withEntryModel preserves empty Model on TurnToolResults carrying CodeCalls.
	codeCalls, usage, _ := toolexec.CodeCallsAndUsageFromResults([]tool.ExecResult{{
		ToolName: "run_code",
		CallID:   "outer-1",
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID: "outer-1",
			LLMCalls: []schema.CodeLLMCallRecord{
				{QueryID: "q-ok", InputTokens: 100, OutputTokens: 25, CacheReadTokens: 12, TotalTokens: 137},
				{QueryID: "q-bad-schema", InputTokens: 80, OutputTokens: 15, CacheReadTokens: 7, CacheWriteTokens: 4, TotalTokens: 106},
			},
		},
	}})
	if usage.InputTokens != 180 || usage.OutputTokens != 40 || usage.TotalTokens != 243 ||
		usage.CacheReadTokens == nil || *usage.CacheReadTokens != 19 ||
		usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 4 {
		t.Fatalf("rolled sub-LM usage = %+v, want in=180 out=40 cr=19 cw=4 total=243", usage)
	}
	turn := sess.withEntryModel(schema.Turn{
		Kind:      schema.TurnToolResults,
		CodeCalls: schema.NewCodeCalls(codeCalls),
		Usage:     usage,
	})
	if turn.Model != "" {
		t.Fatalf("withEntryModel stamped Model=%q on TurnToolResults carrying CodeCalls, want empty", turn.Model)
	}
}

type blockingListModelsProtocol struct {
	id         string
	mu         sync.Mutex
	armBlock   bool
	listedCh   chan struct{}
	canceledCh chan struct{}
	listErrCh  chan error
	once       sync.Once
}

func (p *blockingListModelsProtocol) ID() string            { return p.id }
func (*blockingListModelsProtocol) PrunablePaths() []string { return nil }
func (*blockingListModelsProtocol) BuildBody(llm.Request, registry.Resolved) (map[string]any, error) {
	return map[string]any{}, nil
}
func (*blockingListModelsProtocol) Complete(_ context.Context, req llm.Request, _ registry.Resolved) (llm.Response, error) {
	return llm.Response{Provider: req.Provider, Model: req.Model, Message: llm.Assistant("ok")}, nil
}
func (*blockingListModelsProtocol) Stream(context.Context, llm.Request, registry.Resolved) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (*blockingListModelsProtocol) CountTokens(context.Context, llm.Request, registry.Resolved) (int, error) {
	return 0, llm.ErrInputTokenCountUnsupported
}
func (p *blockingListModelsProtocol) ListModels(ctx context.Context, _ registry.Resolved) ([]registry.Model, error) {
	p.mu.Lock()
	block := p.armBlock
	p.mu.Unlock()
	if !block {
		return []registry.Model{{ID: "gpt-5.6"}}, nil
	}
	p.once.Do(func() { close(p.listedCh) })
	<-ctx.Done()
	if p.listErrCh != nil {
		select {
		case p.listErrCh <- ctx.Err():
		default:
		}
	}
	close(p.canceledCh)
	return nil, ctx.Err()
}

func TestCompleteSingleShot_CancelsLiveModelListingPromptlyOnContextCancel(t *testing.T) {
	const protoID = "test-proto-singlecall-blocking-list"
	proto := &blockingListModelsProtocol{
		id:         protoID,
		listedCh:   make(chan struct{}),
		canceledCh: make(chan struct{}),
		listErrCh:  make(chan error, 1),
	}
	if existing, ok := llm.ProtocolFor(protoID); ok {
		p := existing.(*blockingListModelsProtocol)
		p.mu.Lock()
		p.armBlock = false
		p.listedCh = make(chan struct{})
		p.canceledCh = make(chan struct{})
		p.listErrCh = make(chan error, 1)
		p.once = sync.Once{}
		p.mu.Unlock()
		proto = p
	} else {
		llm.RegisterProtocol(proto)
	}

	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"sc-home":   {Base: "openai-codex", Protocol: protoID},
			"sc-target": {Base: "openai-codex", Protocol: protoID},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "sc-home" && inst.Name != "sc-target" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	prof, err := provider.Resolve(r, "sc-home/gpt-5.6")
	if err != nil {
		t.Fatalf("provider.Resolve: %v", err)
	}
	dir := t.TempDir()
	sess, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	proto.mu.Lock()
	proto.armBlock = true
	proto.mu.Unlock()

	callCtx, cancel := context.WithCancel(tripwireCtx(t))
	defer cancel()

	done := make(chan singlecall.Result, 1)
	go func() {
		done <- sess.completeSingleShot(callCtx, singlecall.Request{
			Prompt: "hello",
			Model:  "sc-target/gpt-5.6",
		})
	}()

	hangGuard := tripwireCtx(t)
	select {
	case <-proto.listedCh:
	case <-hangGuard.Done():
		t.Fatal("timed out waiting for ListModels to start")
	}
	cancel()

	select {
	case listErr := <-proto.listErrCh:
		if !errors.Is(listErr, context.Canceled) {
			t.Fatalf("ListModels observed %v, want context.Canceled (not the enumeration deadline)", listErr)
		}
		if errors.Is(listErr, context.DeadlineExceeded) {
			t.Fatalf("ListModels observed %v, want caller cancellation, not context.DeadlineExceeded", listErr)
		}
	case <-hangGuard.Done():
		t.Fatal("ListModels did not observe its context canceled")
	}
	select {
	case <-proto.canceledCh:
	case <-hangGuard.Done():
		t.Fatal("ListModels context was not canceled promptly when cell context canceled")
	}
	res := <-done
	if !errors.Is(res.Err, context.Canceled) {
		t.Fatalf("completeSingleShot err after cancel = %v, want context.Canceled", res.Err)
	}
}

// toggledDegradeStrategy is a context strategy whose AfterAction can be
// switched between failing and succeeding, so a test can drive a
// degrade / recover / degrade sequence through the session's warning path.
type toggledDegradeStrategy struct{ fail atomic.Bool }

func (s *toggledDegradeStrategy) Name() string { return "toggled-degrade" }
func (s *toggledDegradeStrategy) Tools() []tool.RegisteredTool {
	return nil
}
func (s *toggledDegradeStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return nil
}
func (s *toggledDegradeStrategy) AfterAction(context.Context, []schema.Turn, *llm.Client) error {
	if s.fail.Load() {
		return errors.New("auxiliary summarization failed")
	}
	return nil
}

// TestNotifyStrategyAfterAction_DedupsRepeatedFailureAndClearsOnRecovery pins
// the strategy degradation contract: a persistently failing opt-in strategy
// emits exactly one warning per failing streak (no flood), while a successful
// AfterAction clears the degraded state so a later failure warns again. The
// main turn is never failed — notifyStrategyAfterAction returns nil.
func TestNotifyStrategyAfterAction_DedupsRepeatedFailureAndClearsOnRecovery(t *testing.T) {
	t.Parallel()
	toggle := &toggledDegradeStrategy{}
	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: toggle},
	}))
	col := newChanCollector()
	go col.drain(sess)

	// Three consecutive failures of the same streak produce one warning.
	toggle.fail.Store(true)
	for range 3 {
		if err := sess.notifyStrategyAfterAction(context.Background()); err != nil {
			t.Fatalf("notifyStrategyAfterAction returned err = %v, want nil (warning only)", err)
		}
	}

	// A successful AfterAction clears the degraded state.
	toggle.fail.Store(false)
	if err := sess.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("recovery call returned err = %v, want nil", err)
	}

	// The next failure is a new streak and warns again.
	toggle.fail.Store(true)
	if err := sess.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("post-recovery failure returned err = %v, want nil", err)
	}

	sess.Close()
	<-col.done

	if got := len(col.warnings()); got != 2 {
		t.Fatalf("expected exactly 2 degradation warnings (one per failing streak), got %d: %v", got, col.messages())
	}
}

// failingManageContextStrategy is a context strategy whose ManageContext always
// fails, to drive request preparation through a strategy error.
type failingManageContextStrategy struct{ toggledDegradeStrategy }

func (*failingManageContextStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return errors.New("context management failed")
}

// A strategy that fails to manage context degrades to a warning: the round
// still prepares and sends its request.
func TestPrepareModelRequest_ManageContextFailureWarnsAndStillPreparesTheRequest(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: &failingManageContextStrategy{}},
	}))
	col := newChanCollector()
	go col.drain(sess)

	var timings events.RoundTimings
	prepared, err := sess.prepareModelRequestWithError(context.Background(), 1, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError returned err = %v, want nil (warning only)", err)
	}
	if len(req.Messages) == 0 {
		t.Fatal("the request was prepared with no messages")
	}

	sess.Close()
	<-col.done
	if got := len(col.warnings()); got != 1 {
		t.Fatalf("expected exactly 1 warning for the failed ManageContext, got %d: %v", got, col.messages())
	}
}

func waitForLiveSubagentRun(t *testing.T, child *subagent) {
	t.Helper()
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	if done == nil {
		t.Fatal("child has no done channel")
	}
	ctx := tripwireCtx(t)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for subagent run to finish")
	}
	testwait.Until(t, "subagent to settle out of running state", func() bool {
		child.mu.Lock()
		blocked := child.startBlockedLocked()
		child.mu.Unlock()
		return !blocked
	})
}

func countSubagentTranscriptTurns(t *testing.T, s *Session) (noToolSteers, delegateNudges, communicateTurns, acceptedCommunicateTurns, acceptedAssistantTurns int, acceptedAssistantTexts []string) {
	t.Helper()
	for _, turn := range transcriptTurnsOf(t, s) {
		switch turn.Kind {
		case schema.TurnSteering:
			switch turn.SteeringKind {
			case events.SteeringKindNoToolCalls:
				noToolSteers++
			case events.SteeringKindDelegateNudge:
				delegateNudges++
			}
		case schema.TurnCommunicate:
			communicateTurns++
			if turn.AcceptedReply {
				acceptedCommunicateTurns++
			}
		case schema.TurnAssistant:
			if turn.AcceptedReply {
				acceptedAssistantTurns++
				acceptedAssistantTexts = append(acceptedAssistantTexts, lastAgentText(turn.Message))
			}
		}
	}
	return noToolSteers, delegateNudges, communicateTurns, acceptedCommunicateTurns, acceptedAssistantTurns, acceptedAssistantTexts
}

func assertReportedDelegatePacket(t *testing.T, parent *Session, delegateID, wantReport string) delegatestore.TerminalPacket {
	t.Helper()
	aggregate := delegateAggregateSnapshot(t, parent.delegateController, delegateID)
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted {
		t.Fatalf("aggregate LatestOutcome = %#v, want completed", aggregate.LatestOutcome)
	}
	packet := loadDelegateTerminalPacket(t, parent, delegateID)
	if packet.Kind != delegatestore.PacketReported {
		t.Fatalf("packet Kind = %s, want reported", packet.Kind)
	}
	var gotMessage string
	if err := json.Unmarshal(packet.Message, &gotMessage); err != nil {
		t.Fatalf("unmarshal packet.Message: %v", err)
	}
	if gotMessage != wantReport {
		t.Fatalf("packet.Message = %q, want %q", gotMessage, wantReport)
	}
	return packet
}

func runSubagentLiveOwnedWorkCase(t *testing.T, parkPreArm bool) {
	t.Helper()
	env := newHeldJobEnvironment(t.TempDir())
	armEntered := make(chan struct{})
	releaseArm := make(chan struct{})
	var armOnce, releaseArmOnce sync.Once
	t.Cleanup(func() {
		releaseArmOnce.Do(func() { close(releaseArm) })
		env.releaseJob()
	})
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "bg-shell",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return bareTextResponse("Waiting for background shell...", llm.FinishReasonStop)
		},
		func(llm.Request) llm.Response {
			return bareTextResponse("Prose acknowledgment on notification wake", llm.FinishReasonStop)
		},
		func(llm.Request) llm.Response {
			releaseArmOnce.Do(func() { close(releaseArm) })
			return agenttest.FinalResponse("Verified after job completed")
		},
	)
	parent := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
	res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "run shell and report"})
	if res.Err != nil {
		t.Fatalf("createDelegate: %v", res.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
	if err != nil {
		t.Fatalf("decodeRef: %v", err)
	}
	child := parent.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}

	ctx := tripwireCtx(t)
	select {
	case <-env.started:
	case <-ctx.Done():
		t.Fatal("child background shell did not start")
	}
	// Bare text while live work runs must park quietly automatically (zero
	// premature report to parent, zero no-tool-calls spin) until job wakes.
	testwait.Until(t, "subagent bare text to park quietly while background job runs", func() bool {
		return len(adapter.Requests()) >= 2 && child.sess.quietlyYielded() && child.sess.drainHeld.Load()
	})
	if noTool, _, _, _, accAsst, _ := countSubagentTranscriptTurns(t, child.sess); noTool != 0 || accAsst != 0 {
		t.Fatalf("while live job running: noTool=%d accAsst=%d, want 0/0", noTool, accAsst)
	}
	var sawQuietTurn bool
	for _, turn := range transcriptTurnsOf(t, child.sess) {
		if turn.Kind == schema.TurnAssistant && turn.QuietYield {
			sawQuietTurn = true
		}
	}
	if !sawQuietTurn {
		t.Fatal("bare-text quiet park did not record TurnAssistant.QuietYield=true")
	}
	if parkPreArm {
		updateSessionTestConfig(child.sess, func(cfg *testConfig) {
			cfg.delegateAttentionArmFault = func() error {
				armOnce.Do(func() {
					close(armEntered)
					<-releaseArm
				})
				return nil
			}
		})
	}
	// Release the background shell so the drain runs EntryNotification.
	env.releaseJob()
	if parkPreArm {
		select {
		case <-armEntered:
		case <-ctx.Done():
			t.Fatal("child shell finalization did not reach pre-arm boundary")
		}
	}
	waitForLiveSubagentRun(t, child)

	if got := len(adapter.Requests()); got != 4 {
		t.Fatalf("provider requests = %d, want 4", got)
	}
	assertReportedDelegatePacket(t, parent, res.DelegateID, "Verified after job completed")
	noTool, nudges, _, _, _, _ := countSubagentTranscriptTurns(t, child.sess)
	if noTool != 1 || nudges != 0 {
		t.Fatalf("noToolSteers = %d (want 1 after job completed), delegateNudges = %d (want 0)", noTool, nudges)
	}
}

func TestSubagentBareTextFallback(t *testing.T) {
	t.Parallel()

	t.Run("untyped_idle_direct_finish", func(t *testing.T) {
		t.Parallel()
		const wantReport = "Subagent direct bare-text final report"
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return bareTextResponse(wantReport, llm.FinishReasonStop)
		})
		parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "report directly"})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef: %v", err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}
		waitForLiveSubagentRun(t, child)

		if got := len(adapter.Requests()); got != 1 {
			t.Fatalf("provider requests = %d, want 1", got)
		}
		assertReportedDelegatePacket(t, parent, res.DelegateID, wantReport)
		noTool, nudges, commTurns, accComm, accAsst, accTexts := countSubagentTranscriptTurns(t, child.sess)
		if noTool != 0 || nudges != 0 || commTurns != 0 || accComm != 0 || accAsst != 1 || len(accTexts) != 1 || accTexts[0] != wantReport {
			t.Fatalf("transcript counts = noTool:%d nudges:%d comm:%d accComm:%d accAsst:%d texts:%q, want 0/0/0/0/1/%q",
				noTool, nudges, commTurns, accComm, accAsst, accTexts, wantReport)
		}
		child.sess.mu.Lock()
		latest := child.sess.latestReport
		child.sess.mu.Unlock()
		if latest.phase != commBoundarySettled || latest.text != wantReport || latest.reply != wantReport {
			t.Fatalf("latestReport = %+v, want settled with %q", latest, wantReport)
		}
	})

	t.Run("untyped_idle_after_tool_call", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		probePath := filepath.Join(dir, "finding.txt")
		if err := os.WriteFile(probePath, []byte("confirmed defect\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		const wantReport = "Found confirmed defect in finding.txt"
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				args, _ := json.Marshal(map[string]any{"file_path": probePath})
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "read-1", Name: "read_file", Arguments: args, Type: "function"})
			},
			func(llm.Request) llm.Response {
				return bareTextResponse(wantReport, llm.FinishReasonStop)
			},
		)
		parent := newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()))
		res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "inspect finding.txt"})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef: %v", err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}
		waitForLiveSubagentRun(t, child)

		if got := len(adapter.Requests()); got != 2 {
			t.Fatalf("provider requests = %d, want 2", got)
		}
		assertReportedDelegatePacket(t, parent, res.DelegateID, wantReport)
		noTool, nudges, commTurns, _, accAsst, accTexts := countSubagentTranscriptTurns(t, child.sess)
		if noTool != 0 || nudges != 0 || commTurns != 0 || accAsst != 1 || len(accTexts) != 1 || accTexts[0] != wantReport {
			t.Fatalf("transcript counts = noTool:%d nudges:%d comm:%d accAsst:%d texts:%q",
				noTool, nudges, commTurns, accAsst, accTexts)
		}
	})

	t.Run("progress_update_and_resume_generation_2", func(t *testing.T) {
		t.Parallel()
		const gen1Report = "Generation 1 bare-text report"
		const gen2Report = "Generation 2 bare-text report"
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return updateResponse("prog-1", "Halfway through inspection")
			},
			func(llm.Request) llm.Response {
				return bareTextResponse(gen1Report, llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				return bareTextResponse(gen2Report, llm.FinishReasonStop)
			},
		)
		parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "report with progress update"})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef: %v", err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}
		waitForLiveSubagentRun(t, child)

		assertReportedDelegatePacket(t, parent, res.DelegateID, gen1Report)
		if !child.sess.communicateUpdate() {
			t.Fatal("communicateUpdate() = false after end_turn=false + bare-text finish")
		}
		child.sess.mu.Lock()
		gen1Latest := child.sess.latestReport
		child.sess.mu.Unlock()
		if !gen1Latest.updated || gen1Latest.phase != commBoundarySettled || gen1Latest.reply != gen1Report {
			t.Fatalf("gen1 latestReport = %+v, want updated=true settled %q", gen1Latest, gen1Report)
		}
		noTool, nudges, commTurns, accComm, accAsst, accTexts := countSubagentTranscriptTurns(t, child.sess)
		if noTool != 0 || nudges != 0 || commTurns != 1 || accComm != 0 || accAsst != 1 || len(accTexts) != 1 || accTexts[0] != gen1Report {
			t.Fatalf("gen1 transcript counts = noTool:%d nudges:%d comm:%d accComm:%d accAsst:%d texts:%q",
				noTool, nudges, commTurns, accComm, accAsst, accTexts)
		}

		// Generation 2: resume the idle delegate with delegate_send.
		sendOutcome := (delegateRuntime{owner: parent}).send(tripwireCtx(t), res.DelegateID, "Now give follow-up findings", 60_000)
		if sendOutcome.result.Err != nil || sendOutcome.result.Output != gen2Report {
			t.Fatalf("generation 2 delegate_send = %+v, want Output=%q", sendOutcome.result, gen2Report)
		}
		if sendOutcome.commit != nil {
			if _, err := sendOutcome.commit.Complete(true); err != nil {
				t.Fatalf("commit gen2 delivery: %v", err)
			}
		}
		waitForLiveSubagentRun(t, child)

		assertReportedDelegatePacket(t, parent, res.DelegateID, gen2Report)
		child.sess.mu.Lock()
		gen2Latest := child.sess.latestReport
		child.sess.mu.Unlock()
		if gen2Latest.phase != commBoundarySettled || gen2Latest.reply != gen2Report {
			t.Fatalf("gen2 latestReport = %+v, want settled %q", gen2Latest, gen2Report)
		}
		noTool, nudges, commTurns, accComm, accAsst, accTexts = countSubagentTranscriptTurns(t, child.sess)
		if noTool != 0 || nudges != 0 || commTurns != 1 || accComm != 0 || accAsst != 2 || len(accTexts) != 2 || accTexts[1] != gen2Report {
			t.Fatalf("gen2 transcript counts = noTool:%d nudges:%d comm:%d accComm:%d accAsst:%d texts:%q",
				noTool, nudges, commTurns, accComm, accAsst, accTexts)
		}
	})

	t.Run("subagent_live_owned_work", func(t *testing.T) {
		t.Parallel()
		runSubagentLiveOwnedWorkCase(t, false)
	})

	t.Run("subagent_live_owned_work_pre_arm_recheck", func(t *testing.T) {
		t.Parallel()
		runSubagentLiveOwnedWorkCase(t, true)
	})

	t.Run("result_schema_rejected", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return bareTextResponse("Unstructured draft", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				return communicateWithStructured("Structured final report", map[string]any{"summary": "ok"})
			},
		)
		parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		res := parent.createDelegate(tripwireCtx(t), delegateArgs{
			Task: "return structured summary",
			ResultSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"summary": map[string]any{"type": "string"},
				},
				"required": []string{"summary"},
			},
		})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef: %v", err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}
		waitForLiveSubagentRun(t, child)

		noTool, nudges, _, _, _, _ := countSubagentTranscriptTurns(t, child.sess)
		if noTool != 1 || nudges != 0 || len(adapter.Requests()) != 2 {
			t.Fatalf("noTool=%d nudges=%d requests=%d, want 1/0/2", noTool, nudges, len(adapter.Requests()))
		}
		packet := assertReportedDelegatePacket(t, parent, res.DelegateID, "Structured final report")
		if packet.StructuredResultValid == nil || !*packet.StructuredResultValid {
			t.Fatalf("StructuredResultValid = %v, want true", packet.StructuredResultValid)
		}
	})

	t.Run("entry_delegate_attention_bare_text_parks_quietly", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return bareTextResponse("Attention prose", llm.FinishReasonStop)
			},
		)
		s, c, lease := newAttentionDelegateTestSession(t, t.TempDir(), adapter)
		ctx := context.WithValue(tripwireCtx(t), delegateRunLeaseContextKey{}, lease)
		if _, _, err := s.processOneInput(ctx, "inspect attention", nil, EntryDelegateAttention, nil); err != nil {
			t.Fatalf("processOneInput: %v", err)
		}
		noTool, _, _, _, _, _ := countSubagentTranscriptTurns(t, s)
		if noTool != 0 || len(adapter.Requests()) != 1 || !s.quietlyYielded() {
			t.Fatalf("noTool=%d requests=%d quietlyYielded=%v, want 0/1/true", noTool, len(adapter.Requests()), s.quietlyYielded())
		}
		decision, err := c.completionDecision(lease)
		if err != nil {
			t.Fatalf("completionDecision: %v", err)
		}
		if decision != children.FinishNoAction {
			t.Fatalf("completionDecision = %v, want children.FinishNoAction", decision)
		}
		var sawQuietTurn bool
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Kind == schema.TurnAssistant && turn.QuietYield {
				sawQuietTurn = true
			}
		}
		if !sawQuietTurn {
			t.Fatal("attention bare-text quiet park did not record TurnAssistant.QuietYield=true")
		}
	})

	t.Run("stop_hook_block_and_replace", func(t *testing.T) {
		t.Parallel()
		t.Run("block", func(t *testing.T) {
			t.Parallel()
			stateFile := filepath.Join(t.TempDir(), "stop-count")
			hookCmd := `if [ ! -f ` + `"` + stateFile + `"` + ` ]; then touch ` + `"` + stateFile + `"` + `; printf '%s' '{"decision":"block","reason":"Verify again"}'; else printf '%s' '{}'; fi`
			hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{
				"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			pluginDir := writePluginHooks(t, "subagent-stop-block", string(hooksJSON))
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response {
					return bareTextResponse("Draft 1", llm.FinishReasonStop)
				},
				func(llm.Request) llm.Response {
					return bareTextResponse("Draft 2", llm.FinishReasonStop)
				},
			)
			parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				PluginDirs:       []string{pluginDir},
				AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			}))
			res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "draft with stop block"})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			_, childID, _ := transcriptsearch.DecodeRef(res.TranscriptRef)
			child := parent.subagents.get(childID)
			waitForLiveSubagentRun(t, child)

			if got := len(adapter.Requests()); got != 2 {
				t.Fatalf("provider requests = %d, want 2", got)
			}
			assertReportedDelegatePacket(t, parent, res.DelegateID, "Draft 2")
			noTool, nudges, commTurns, _, accAsst, accTexts := countSubagentTranscriptTurns(t, child.sess)
			if noTool != 0 || nudges != 0 || commTurns != 0 || accAsst != 1 || len(accTexts) != 1 || accTexts[0] != "Draft 2" {
				t.Fatalf("transcript counts = noTool:%d nudges:%d comm:%d accAsst:%d texts:%q", noTool, nudges, commTurns, accAsst, accTexts)
			}
		})

		t.Run("replace", func(t *testing.T) {
			t.Parallel()
			hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{
				"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": `printf '%s' '{"continue":false,"stopReason":"Stop replaced reply"}'`}}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			pluginDir := writePluginHooks(t, "subagent-stop-replace", string(hooksJSON))
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return bareTextResponse("Vetoed draft", llm.FinishReasonStop)
			})
			parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				PluginDirs:       []string{pluginDir},
				AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			}))
			res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "draft replaced by stop"})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			_, childID, _ := transcriptsearch.DecodeRef(res.TranscriptRef)
			child := parent.subagents.get(childID)
			waitForLiveSubagentRun(t, child)

			if got := len(adapter.Requests()); got != 1 {
				t.Fatalf("provider requests = %d, want 1", got)
			}
			assertReportedDelegatePacket(t, parent, res.DelegateID, "Stop replaced reply")
			noTool, nudges, commTurns, accComm, accAsst, _ := countSubagentTranscriptTurns(t, child.sess)
			if noTool != 0 || nudges != 0 || commTurns != 1 || accComm != 1 || accAsst != 0 {
				t.Fatalf("transcript counts = noTool:%d nudges:%d comm:%d accComm:%d accAsst:%d, want 0/0/1/1/0",
					noTool, nudges, commTurns, accComm, accAsst)
			}
		})
	})

	t.Run("subagent_stop_hook", func(t *testing.T) {
		t.Parallel()
		t.Run("inspect_last_assistant_and_block", func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			capture := filepath.Join(dir, "subagent-stop-capture.jsonl")
			stateFile := filepath.Join(dir, "subagent-stop-count")
			hookCmd := appendStdinHook(capture) + `; if [ ! -f ` + `"` + stateFile + `"` + ` ]; then touch ` + `"` + stateFile + `"` + `; printf '%s' '{"decision":"block","reason":"Check more before stopping"}'; else printf '%s' '{}'; fi`
			hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{
				"SubagentStop": []any{map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": hookCmd}}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			pluginDir := writePluginHooks(t, "subagentstop-block", string(hooksJSON))
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response {
					return bareTextResponse("Draft 1", llm.FinishReasonStop)
				},
				func(llm.Request) llm.Response {
					return bareTextResponse("Final verified draft", llm.FinishReasonStop)
				},
			)
			parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				PluginDirs:       []string{pluginDir},
				AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			}))
			res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "draft with subagent stop block"})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			_, childID, _ := transcriptsearch.DecodeRef(res.TranscriptRef)
			child := parent.subagents.get(childID)
			waitForLiveSubagentRun(t, child)

			assertReportedDelegatePacket(t, parent, res.DelegateID, "Final verified draft")
			captured := decodeHookCapture(t, capture)
			if len(captured) != 1 {
				t.Fatalf("SubagentStop invocations = %d, want 1", len(captured))
			}
			if msg, _ := captured[0]["last_assistant_message"].(string); msg != "Draft 1" {
				t.Fatalf("SubagentStop last_assistant_message = %q, want %q", msg, "Draft 1")
			}
		})

		t.Run("stop_replaces_reply", func(t *testing.T) {
			t.Parallel()
			hooksJSON, err := json.Marshal(map[string]any{"hooks": map[string]any{
				"SubagentStop": []any{map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": `printf '%s' '{"continue":false,"stopReason":"SubagentStop replaced"}'`}}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			pluginDir := writePluginHooks(t, "subagentstop-replace", string(hooksJSON))
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return bareTextResponse("Draft 1", llm.FinishReasonStop)
			})
			parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				PluginDirs:       []string{pluginDir},
				AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			}))
			res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "draft replaced by subagent stop"})
			if res.Err != nil {
				t.Fatalf("createDelegate: %v", res.Err)
			}
			_, childID, _ := transcriptsearch.DecodeRef(res.TranscriptRef)
			child := parent.subagents.get(childID)
			waitForLiveSubagentRun(t, child)

			assertReportedDelegatePacket(t, parent, res.DelegateID, "SubagentStop replaced")
		})
	})

	t.Run("store_error_fails_safe", func(t *testing.T) {
		t.Parallel()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return bareTextResponse("Should fail safe when job store errors", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("Recovered explicitly")
			},
		)
		s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
		s.cfg.spawn.parentSessionID = "parent"
		if err := s.jobManager.closeStoreOnly(); err != nil {
			t.Fatalf("close job store: %v", err)
		}
		got, err := s.ProcessInputKind(tripwireCtx(t), "Question", nil, EntryUserInput)
		if err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		noTool, _, _, _, _, _ := countSubagentTranscriptTurns(t, s)
		if noTool != 1 || got != "Recovered explicitly" || len(adapter.Requests()) != 2 {
			t.Fatalf("noTool=%d got=%q requests=%d, want 1 / Recovered explicitly / 2", noTool, got, len(adapter.Requests()))
		}
	})

	t.Run("persisted_shell_attention_blocks_bare_text_until_presented", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		t.Cleanup(env.releaseJob)

		shellFinishedBeforeBareReply := make(chan struct{})
		releaseStep2 := make(chan struct{})
		var step3Req llm.Request
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				close(shellFinishedBeforeBareReply)
				<-releaseStep2
				return bareTextResponse("Premature bare text before reading completed shell", llm.FinishReasonStop)
			},
			func(req llm.Request) llm.Response {
				step3Req = req
				return bareTextResponse("Bare prose on notification wake", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("Reported after reading persisted shell attention")
			},
		)
		parent := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "run shell and report"})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef: %v", err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}

		ctx := tripwireCtx(t)
		select {
		case <-env.started:
		case <-ctx.Done():
			t.Fatal("child background shell did not start")
		}
		select {
		case <-shellFinishedBeforeBareReply:
		case <-ctx.Done():
			t.Fatal("child did not reach step 2")
		}
		// Release the background shell mid-round and wait until persistStableShellAttention
		// removes it from jm.running (so treeHasOutstandingWork alone is false) while its
		// unpresented attention row is durable in the child's transcript.
		env.releaseJob()
		testwait.Until(t, "shell finished into persisted stable attention with empty running map", func() bool {
			outstanding, err := child.sess.treeHasOutstandingWork()
			if err != nil || outstanding {
				return false
			}
			ids, err := child.sess.automaticDelegateAttentionIDs()
			return err == nil && len(ids) == 1
		})
		drainable, err := child.sess.subagentHasDrainableWork()
		if err != nil || !drainable {
			t.Fatalf("subagentHasDrainableWork() = %v, %v; want true, nil for unpresented shell attention", drainable, err)
		}
		close(releaseStep2)

		waitForLiveSubagentRun(t, child)
		if got := len(adapter.Requests()); got != 4 {
			t.Fatalf("provider requests = %d, want 4 (shell -> quiet-parked unpresented bare text -> notification bare text steered -> explicit final report)", got)
		}
		if !requestContainsText(step3Req, "child shell complete") {
			t.Fatalf("step 3 request did not present persisted shell attention: %+v", step3Req.Messages)
		}
		assertReportedDelegatePacket(t, parent, res.DelegateID, "Reported after reading persisted shell attention")
		noTool, nudges, commTurns, accComm, accAsst, _ := countSubagentTranscriptTurns(t, child.sess)
		if noTool != 1 || nudges != 0 || commTurns != 1 || accComm != 0 || accAsst != 0 {
			t.Fatalf("transcript counts = noTool:%d nudges:%d comm:%d accComm:%d accAsst:%d, want 1/0/1/0/0",
				noTool, nudges, commTurns, accComm, accAsst)
		}
		var sawQuietTurn bool
		for _, turn := range transcriptTurnsOf(t, child.sess) {
			if turn.Kind == schema.TurnAssistant && turn.QuietYield {
				sawQuietTurn = true
			}
		}
		if !sawQuietTurn {
			t.Fatal("step 2 unpresented bare text did not record TurnAssistant.QuietYield=true")
		}
	})

	t.Run("persisted_shell_attention_allows_quiet_yield_and_drains", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		t.Cleanup(env.releaseJob)

		inQuietYieldReq := make(chan struct{})
		releaseQuietYieldReq := make(chan struct{})
		var drainReq llm.Request
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				close(inQuietYieldReq)
				<-releaseQuietYieldReq
				return quietYieldResponse("quiet-after-persisted-shell", `{"content":"waiting on shell","next":"log_quietly_and_end_turn"}`)
			},
			func(req llm.Request) llm.Response {
				drainReq = req
				return agenttest.FinalResponse("Reported after draining persisted shell attention")
			},
		)
		parent := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		res := parent.createDelegate(tripwireCtx(t), delegateArgs{Task: "run shell and report"})
		if res.Err != nil {
			t.Fatalf("createDelegate: %v", res.Err)
		}
		_, childID, err := transcriptsearch.DecodeRef(res.TranscriptRef)
		if err != nil {
			t.Fatalf("decodeRef: %v", err)
		}
		child := parent.subagents.get(childID)
		if child == nil {
			t.Fatalf("subagent %s not found", childID)
		}

		ctx := tripwireCtx(t)
		select {
		case <-env.started:
		case <-ctx.Done():
			t.Fatal("child background shell did not start")
		}
		select {
		case <-inQuietYieldReq:
		case <-ctx.Done():
			t.Fatal("child did not reach quiet-yield request")
		}
		// Finish the shell while the quiet-yield request is in flight: step 2's
		// request was built without the completion, and persistStableShellAttention
		// empties jm.running before communicate({}) executes.
		env.releaseJob()
		testwait.Until(t, "shell finished into persisted stable attention while quiet-yield request in flight", func() bool {
			outstanding, err := child.sess.treeHasOutstandingWork()
			if err != nil || outstanding {
				return false
			}
			ids, err := child.sess.automaticDelegateAttentionIDs()
			return err == nil && len(ids) == 1
		})
		close(releaseQuietYieldReq)

		waitForLiveSubagentRun(t, child)
		if got := len(adapter.Requests()); got != 3 {
			t.Fatalf("provider requests = %d, want 3 (shell -> quiet yield -> drain notification report)", got)
		}
		if !requestContainsText(drainReq, "child shell complete") {
			t.Fatalf("drain notification request did not carry persisted shell completion: %+v", drainReq.Messages)
		}
		var quietAccepted bool
		var completions int
		for _, turn := range transcriptTurnsOf(t, child.sess) {
			if turn.Kind == schema.TurnCompletion {
				completions++
			}
			if turn.Kind != schema.TurnToolResults {
				continue
			}
			for _, part := range turn.Message.Content {
				if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
					continue
				}
				if part.ToolResult.ToolCallID == "quiet-after-persisted-shell" {
					if part.ToolResult.IsError {
						t.Fatalf("quiet yield communicate({}) returned error: %s", part.ToolResult.Content)
					}
					if !schema.IsQuietCommunicateState(part.ToolResult.ToolState) {
						t.Fatalf("quiet yield communicate({}) ToolState = %s, want quiet state", string(part.ToolResult.ToolState))
					}
					quietAccepted = true
				}
			}
		}
		if !quietAccepted {
			t.Fatal("missing accepted quiet communicate({}) tool result in child transcript")
		}
		if completions != 2 {
			t.Fatalf("TurnCompletion entries = %d, want 2 (initial quiet yield + drain notification turn)", completions)
		}
		assertReportedDelegatePacket(t, parent, res.DelegateID, "Reported after draining persisted shell attention")
		noTool, nudges, _, _, _, _ := countSubagentTranscriptTurns(t, child.sess)
		if noTool != 0 || nudges != 0 {
			t.Fatalf("noToolSteers = %d (want 0), delegateNudges = %d (want 0)", noTool, nudges)
		}
	})

	t.Run("direct_nil_store_subagent_is_eligible", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, withSteps(func(llm.Request) llm.Response {
			return bareTextResponse("Direct subagent answer", llm.FinishReasonStop)
		}))
		s.cfg.spawn.parentSessionID = "parent"
		got, err := s.ProcessInputKind(tripwireCtx(t), "Question", nil, EntryUserInput)
		if err != nil || got != "Direct subagent answer" || s.State() != SessionIdle {
			t.Fatalf("got=%q state=%v err=%v", got, s.State(), err)
		}
	})
}
