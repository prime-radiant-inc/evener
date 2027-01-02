package agent

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestDeferredStubDirectDispatchHooksAndSchemaDisclosure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var hookMu sync.Mutex
	var hookEvents []string
	hookClient := llm.NewClient()
	hookStep := func(req llm.Request) llm.Response {
		hookMu.Lock()
		hookEvents = append(hookEvents, req.Messages[len(req.Messages)-1].Text())
		hookMu.Unlock()
		return agenttest.FinalResponse(`{"ok":true}`)
	}
	hookSteps := []func(req llm.Request) llm.Response{hookStep, hookStep}
	hookClient.Register(newFakeAdapter("openai", hookSteps...))
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "^job_list$",
		Type:    "prompt",
		Prompt:  "pre hook",
		Timeout: 5,
	})
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "^job_list$",
		Type:    "prompt",
		Prompt:  "post hook",
		Timeout: 5,
	})
	sess.hookRunner = runner

	runTool := func(call llm.ToolCallData) tool.ExecResult {
		t.Helper()
		sess.beginToolRound()
		results := []tool.ExecResult{sess.execTool(tripwireCtx(t), call, "")}
		if err := sess.persistToolResults(tripwireCtx(t), []llm.ToolCallData{call}, results); err != nil {
			t.Fatalf("persistToolResults(%s): %v", call.Name, err)
		}
		return results[0]
	}

	// Direct native invocation of a deferred stub dispatches through toolexec.PrepareToolCall + hooks + ExecutePreparedCall (no intent required at validation).
	okCall := llm.ToolCallData{
		ID:        "stub-1",
		Name:      "job_list",
		Type:      "function",
		Arguments: json.RawMessage(`{}`),
	}
	res := sess.execTool(tripwireCtx(t), okCall, "")
	if res.IsError {
		t.Fatalf("direct job_list({}) failed: %s", res.Output)
	}
	hookMu.Lock()
	gotHooks := len(hookEvents)
	hookMu.Unlock()
	if gotHooks != 2 {
		t.Fatalf("direct pre+post hook dispatches = %d, want 2 (%v)", gotHooks, hookEvents)
	}

	// Unknown parameter on a succeeded deferred JSON tool preserves valid JSON output
	// and discloses its schema once via steering.
	rtBad := runTool(llm.ToolCallData{
		ID:        "stub-rt-bad",
		Name:      "read_transcript",
		Type:      "function",
		Arguments: json.RawMessage(`{"bogus_param":true}`),
	})
	if rtBad.IsError || !json.Valid([]byte(rtBad.Output)) {
		t.Fatalf("succeeded read_transcript output must stay valid JSON, got isErr=%v out=%s", rtBad.IsError, rtBad.Output)
	}
	rtMsgs := sess.drainSteeringForCommunicate()
	if len(rtMsgs) != 1 || !strings.Contains(rtMsgs[0].Text, "<system-notification>") || !strings.Contains(rtMsgs[0].Text, `"name":"read_transcript"`) {
		t.Fatalf("succeeded read_transcript with unknown param should disclose schema via steering once, got: %+v", rtMsgs)
	}
	recordDrainedSteering(t, sess, rtMsgs)
	rtBad2 := runTool(llm.ToolCallData{
		ID:        "stub-rt-bad-2",
		Name:      "read_transcript",
		Type:      "function",
		Arguments: json.RawMessage(`{"bogus_param":true}`),
	})
	if rtMsgs2 := sess.drainSteeringForCommunicate(); len(rtMsgs2) != 0 || strings.Contains(rtBad2.Output, `"name":"read_transcript"`) {
		t.Fatalf("repeat read_transcript with unknown param re-disclosed schema: steer=%+v out=%s", rtMsgs2, rtBad2.Output)
	}

	// Invalid args on an undisclosed deferred tool disclose its compact schema once and succeed on retry.
	badRes := runTool(llm.ToolCallData{
		ID:        "stub-2",
		Name:      "manage_worktree",
		Type:      "function",
		Arguments: json.RawMessage(`{"operation":"bogus"}`),
	})
	if !badRes.IsError {
		t.Fatalf("invalid manage_worktree unexpectedly succeeded: %s", badRes.Output)
	}
	for _, want := range []string{"<system-notification>", `"name":"manage_worktree"`, "call these tools directly by name"} {
		if !strings.Contains(badRes.Output, want) {
			t.Fatalf("invalid manage_worktree Output missing %q, got: %s", want, badRes.Output)
		}
		if !strings.Contains(badRes.FullOutput, want) {
			t.Fatalf("invalid manage_worktree FullOutput missing %q, got: %s", want, badRes.FullOutput)
		}
	}
	assertReactiveDisclosureRequiresIntent(t, "invalid manage_worktree", badRes.Output, "manage_worktree")
	if strings.Contains(badRes.Output, "call_tool") {
		t.Fatalf("deferred schema disclosure must not mention call_tool: %s", badRes.Output)
	}
	retryRes := runTool(llm.ToolCallData{
		ID:        "stub-2-retry",
		Name:      "manage_worktree",
		Type:      "function",
		Arguments: json.RawMessage(`{"operation":"list"}`),
	})
	if retryRes.IsError {
		t.Fatalf("manage_worktree retry with valid args failed: %s", retryRes.Output)
	}

	// Calling deferred job_status with empty args fails validation and discloses its schema cleanly.
	inspectRes := runTool(llm.ToolCallData{
		ID:        "stub-inspect-jobstatus",
		Name:      "job_status",
		Type:      "function",
		Arguments: json.RawMessage(`{}`),
	})
	if !inspectRes.IsError {
		t.Fatalf("job_status({}) unexpectedly succeeded: %s", inspectRes.Output)
	}
	if !strings.Contains(inspectRes.Output, "<system-notification>") || !strings.Contains(inspectRes.Output, `"name":"job_status"`) || !strings.Contains(inspectRes.Output, `"job_id"`) {
		t.Fatalf("job_status({}) should disclose schema cleanly, got:\n%s", inspectRes.Output)
	}

	// call_tool is unregistered and fails as an unknown tool.
	unknownRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "stub-call-tool",
		Name:      "call_tool",
		Type:      "function",
		Arguments: json.RawMessage(`{"name":"job_list"}`),
	}, "")
	if !unknownRes.IsError {
		t.Fatalf("call_tool unexpectedly succeeded: %s", unknownRes.Output)
	}
}

func TestUseSkillDisclosesDeferredSchemasOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	for skillName, toolNames := range skillDeferredToolGroups {
		for _, name := range toolNames {
			if (toolcatalog.PreloadRules{CoreToolNames: map[string]bool{name: true}}).Preloads(name, nil) {
				t.Errorf("skillDeferredToolGroups[%q] includes default-preloaded tool %q", skillName, name)
			}
		}
	}

	// First use_skill("using-worktrees") returns clean skill content and steers manage_worktree schema once.
	res1 := execToolRoundForTest(t, sess, useSkillCall("s1", "using-worktrees"))
	if res1.IsError {
		t.Fatalf("use_skill(using-worktrees) failed: %s", res1.Output)
	}
	if strings.Contains(res1.Output, `"name":"manage_worktree"`) {
		t.Fatalf("first use_skill(using-worktrees) embedded schema into tool result: %s", res1.Output)
	}
	msgs1 := sess.drainSteeringForCommunicate()
	if len(msgs1) != 1 {
		t.Fatalf("steering messages after first use_skill(using-worktrees) = %d, want 1 (%+v)", len(msgs1), msgs1)
	}
	if !strings.Contains(msgs1[0].Text, "<system-notification>") || !strings.Contains(msgs1[0].Text, `"name":"manage_worktree"`) {
		t.Fatalf("first use_skill(using-worktrees) steering missing manage_worktree schema: %s", msgs1[0].Text)
	}
	assertReactiveDisclosureRequiresIntent(t, "use_skill using-worktrees", msgs1[0].Text, "manage_worktree")
	if strings.Contains(msgs1[0].Text, "call_tool") || !strings.Contains(msgs1[0].Text, "call these tools directly by name") {
		t.Fatalf("use_skill disclosure should direct native calls without call_tool: %s", msgs1[0].Text)
	}
	recordDrainedSteering(t, sess, msgs1)
	// Second invocation is idempotent: schema is not injected again.
	res2 := execToolRoundForTest(t, sess, useSkillCall("s2", "using-worktrees"))
	if res2.IsError {
		t.Fatalf("second use_skill(using-worktrees) failed: %s", res2.Output)
	}
	if strings.Contains(res2.Output, `"name":"manage_worktree"`) {
		t.Fatalf("second use_skill(using-worktrees) re-injected schema: %s", res2.Output)
	}
	if msgs2 := sess.drainSteeringForCommunicate(); len(msgs2) != 0 {
		t.Fatalf("second use_skill(using-worktrees) re-steered schema: %+v", msgs2)
	}

	// use_skill("running-jobs") discloses deferred job tools without re-disclosing preloaded delegate or <available_agents>.
	jobsRes := execToolRoundForTest(t, sess, useSkillCall("s3", "running-jobs"))
	if jobsRes.IsError {
		t.Fatalf("use_skill(running-jobs) failed: %s", jobsRes.Output)
	}
	if strings.Contains(jobsRes.Output, `"name":"job_watch"`) {
		t.Fatalf("use_skill(running-jobs) embedded schema into tool result: %s", jobsRes.Output)
	}
	jobMsgs := sess.drainSteeringForCommunicate()
	if len(jobMsgs) != 1 {
		t.Fatalf("steering messages after use_skill(running-jobs) = %d, want 1 (%+v)", len(jobMsgs), jobMsgs)
	}
	for _, want := range []string{`"name":"job_watch"`, `"name":"job_status"`, `"name":"job_stop"`, `"name":"job_list"`} {
		if !strings.Contains(jobMsgs[0].Text, want) {
			t.Errorf("use_skill(running-jobs) steering missing %q:\n%s", want, jobMsgs[0].Text)
		}
	}
	for _, alreadyUpfront := range []string{`"name":"delegate"`, `"name":"delegate_send"`, "<available_agents>"} {
		if strings.Contains(jobMsgs[0].Text, alreadyUpfront) {
			t.Errorf("use_skill(running-jobs) steering re-disclosed upfront %q:\n%s", alreadyUpfront, jobMsgs[0].Text)
		}
	}

	t.Run("4096_char_use_skill_limit_delivers_running_jobs_and_steers_schemas", func(t *testing.T) {
		t.Parallel()
		ldir := t.TempDir()
		initGitRepo(t, ldir)
		lc := llm.NewClient()
		f := newFakeAdapter("openai",
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(useSkillCall("u1", "running-jobs")) },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
		)
		lc.Register(f)
		lsess, err := NewSession(lc, withTestSessionNamer(lc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(ldir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"use_skill": {MaxChars: 4096, Strategy: schema.TruncHeadTail},
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer lsess.Close()
		if _, err := lsess.ProcessInput(tripwireCtx(t), "load running-jobs", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := f.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		var toolResult string
		var toolIsErr bool
		var steeringBuf strings.Builder
		for _, m := range reqs[1].Messages {
			if m.Role == llm.RoleTool {
				for _, p := range m.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						toolResult, _ = p.ToolResult.Content.(string)
						toolIsErr = p.ToolResult.IsError
					}
				}
			}
			if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") {
				steeringBuf.WriteString(m.Text())
				steeringBuf.WriteByte('\n')
			}
		}
		steeringText := steeringBuf.String()
		if toolIsErr {
			t.Fatalf("use_skill(running-jobs) under 4096-char limit failed: %s", toolResult)
		}
		if strings.Contains(toolResult, `"name":"job_watch"`) {
			t.Fatalf("use_skill(running-jobs) embedded deferred schema into tool result:\n%s", toolResult)
		}
		for _, want := range []string{`"name":"job_watch"`, `"name":"job_status"`, `"name":"job_stop"`, `"name":"job_list"`} {
			if !strings.Contains(steeringText, want) {
				t.Errorf("next request steering missing %q:\n%s", want, steeringText)
			}
		}
	})

	t.Run("rejected_use_skill_does_not_mark_schemas_disclosed", func(t *testing.T) {
		t.Parallel()
		ldir := t.TempDir()
		initGitRepo(t, ldir)
		lc := llm.NewClient()
		lc.Register(&fakeAdapter{name: "openai"})
		lsess, err := NewSession(lc, withTestSessionNamer(lc, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(ldir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"use_skill": {MaxChars: 64, Strategy: schema.TruncHeadTail},
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer lsess.Close()
		res := execToolRoundForTest(t, lsess, useSkillCall("u-fail", "running-jobs"))
		if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) {
			t.Fatalf("expected ErrCompleteOutputExceedsLimit, got IsError=%v Err=%v Output=%q", res.IsError, res.Err, res.Output)
		}
		if msgs := lsess.drainSteeringForCommunicate(); len(msgs) != 0 {
			t.Fatalf("rejected use_skill queued steering: %+v", msgs)
		}
		defs, _ := lsess.automaticDeferredSchemaDisclosures([]string{"job_watch"}, map[string]bool{})
		if len(defs) != 1 {
			t.Fatal("rejected use_skill suppressed job_watch disclosure")
		}
	})
}

func TestReactiveDisclosuresOnBackgroundShellTruncationAndCompactNudge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:                t.TempDir(),
		DefaultCommandTimeoutMS: 200,
		AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Background shell command queues job_watch/job_status/job_stop/job_list via steering once without mutating tool_result.
	bg1 := execToolRoundForTest(t, sess, llm.ToolCallData{
		ID:        "sh-1",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"echo bg-job-one","mode":"background","intent":"Testing background shell disclosure"}`),
	})
	if bg1.IsError {
		t.Fatalf("background shell failed: %s", bg1.Output)
	}
	if strings.Contains(bg1.Output, `"name":"job_watch"`) {
		t.Fatalf("background shell mutated tool_result output with schema:\n%s", bg1.Output)
	}
	msgs := sess.drainSteeringForCommunicate()
	if len(msgs) != 1 {
		t.Fatalf("steering messages after first background shell = %d, want 1 (%+v)", len(msgs), msgs)
	}
	for _, want := range []string{"<system-notification>", "Manage or inspect jobs directly:", `"name":"job_watch"`, `"name":"job_status"`, `"name":"job_stop"`, `"name":"job_list"`} {
		if !strings.Contains(msgs[0].Text, want) {
			t.Errorf("first background shell steering missing %q:\n%s", want, msgs[0].Text)
		}
	}
	if strings.Contains(msgs[0].Text, "call_tool") {
		t.Errorf("background shell steering must not mention call_tool:\n%s", msgs[0].Text)
	}
	recordDrainedSteering(t, sess, msgs)

	bg2 := execToolRoundForTest(t, sess, llm.ToolCallData{
		ID:        "sh-2",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"echo bg-job-two","mode":"background","intent":"Testing second background shell"}`),
	})
	if bg2.IsError {
		t.Fatalf("second background shell failed: %s", bg2.Output)
	}
	if msgs := sess.drainSteeringForCommunicate(); len(msgs) != 0 {
		t.Errorf("second background shell should not queue repeat disclosure, got %+v", msgs)
	}

	// Windowed/truncated shell result queues read_transcript via steering once without expanding tool_result.
	big := execToolRoundForTest(t, sess, llm.ToolCallData{
		ID:        "sh-3",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"seq 1 3000","intent":"Testing job ref read_transcript disclosure"}`),
	})
	if strings.Contains(big.Output, `"name":"read_transcript"`) {
		t.Fatalf("windowed shell output mutated tool_result with schema:\n%s", big.Output)
	}
	msgs = sess.drainSteeringForCommunicate()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, `"name":"read_transcript"`) {
		t.Fatalf("windowed shell steering missing read_transcript schema: %+v", msgs)
	}

	// Artifact truncation on a fresh session queues read_transcript via steering once without mutating tool_result.
	sessArt, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(artifact): %v", err)
	}
	defer sessArt.Close()
	sessArt.registerTool("huge_probe", "test-only huge output", map[string]any{"type": "object", "properties": map[string]any{}}, func(context.Context, any) (any, error) {
		return strings.Repeat("x", 25_000), nil
	})
	artRes := execToolRoundForTest(t, sessArt, llm.ToolCallData{ID: "art-1", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Testing artifact disclosure"}`)})
	if !strings.Contains(artRes.Output, "artifact:") {
		t.Fatalf("truncated artifact result missing artifact ref:\n%s", artRes.Output)
	}
	if strings.Contains(artRes.Output, `"name":"read_transcript"`) {
		t.Fatalf("truncated artifact result mutated tool_result with schema:\n%s", artRes.Output)
	}
	artMsgs := sessArt.drainSteeringForCommunicate()
	if len(artMsgs) != 1 || !strings.Contains(artMsgs[0].Text, `"name":"read_transcript"`) {
		t.Fatalf("truncated artifact steering missing read_transcript schema: %+v", artMsgs)
	}

	// Low-context warning discloses compact_context inside the steering nudge.
	p := sess.currentProfile()
	win := p.ContextWindowSize()
	if win <= 0 {
		win = 128_000
	}
	sess.contextMgr.RecordInputTokens(int(float64(win)*0.85), len(sess.history), "")
	if !sess.maybeNudgeSelfCompact(len(sess.cachedSystemPrompt)) {
		t.Fatal("maybeNudgeSelfCompact returned false under high pressure")
	}
	msgs = sess.drainSteeringForCommunicate()
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Text, `"name":"compact_context"`) {
		t.Fatalf("compact nudge missing compact_context schema: %+v", msgs)
	}
}

func TestReactiveDisclosureArrivesInNextRequestSteeringWhileToolResultStaysBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	call := llm.ToolCallData{
		ID:        "sh-bound",
		Name:      "shell",
		Type:      "function",
		Arguments: json.RawMessage(`{"command":"printf 'l0\\nl1\\nl2\\nl3\\nl4\\nl5\\nl6\\nl7\\nl8\\nl9\\n'","intent":"Testing bounded shell result"}`),
	}
	f := newFakeAdapter("openai",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") },
	)
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"shell": {MaxChars: 100_000, MaxLines: 4, Strategy: schema.TruncHeadTail},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "run bounded shell", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	var toolResult string
	var steeringText string
	for _, m := range reqs[1].Messages {
		if m.Role == llm.RoleTool {
			for _, p := range m.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					toolResult, _ = p.ToolResult.Content.(string)
				}
			}
		}
		if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") {
			steeringText = m.Text()
		}
	}
	if strings.Contains(toolResult, `"name":"read_transcript"`) || strings.Count(toolResult, "\n") > 8 {
		t.Fatalf("tool_result exceeded bounds or embedded schema:\n%s", toolResult)
	}
	if !strings.Contains(steeringText, `"name":"read_transcript"`) {
		t.Fatalf("next request missing read_transcript schema in steering turn; messages=%+v", reqs[1].Messages)
	}
}

func TestManagerAndWatchParentKeepJobsUpfront(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	mgr, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		Manager:       true,
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession(Manager): %v", err)
	}
	defer mgr.Close()
	mgrTools := toolNameSetFromDefinitions(mgr.ToolDefinitions())
	mgrByName := make(map[string]llm.ToolDefinition, len(mgr.ToolDefinitions()))
	for _, td := range mgr.ToolDefinitions() {
		mgrByName[td.Name] = td
	}
	for _, want := range []string{"job_list", "job_status", "job_watch", "job_stop", "delegate", "delegate_send", "task_list", "read_transcript", "model_list", "session_control"} {
		if !mgrTools[want] {
			t.Errorf("Manager session missing upfront tool %q", want)
			continue
		}
		assertPreloadedToolDef(t, mgrByName[want])
	}
	assertPreloadedToolDef(t, mgrByName["web_fetch"])
	assertDeferredStubDef(t, mgrByName["compact_context"], "")

	obsCfg := SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	obsCfg.spawn.parentSessionID = "parent"
	obsCfg.spawn.depth = 1
	obsCfg.spawn.parentWatchGranted = true
	var obsFirstReq llm.Request
	obsClient := llm.NewClient()
	obsClient.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		obsFirstReq = req
		return agenttest.FinalResponse("ready")
	}))
	obs, err := NewSession(obsClient, withTestSessionNamer(obsClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), obsCfg)
	if err != nil {
		t.Fatalf("NewSession(observer): %v", err)
	}
	defer obs.Close()
	if _, err := obs.ProcessInput(tripwireCtx(t), "watch parent", nil); err != nil {
		t.Fatalf("observer ProcessInput: %v", err)
	}
	obsTools := toolNameSetFromDefinitions(obs.ToolDefinitions())
	obsByName := make(map[string]llm.ToolDefinition, len(obs.ToolDefinitions()))
	for _, td := range obs.ToolDefinitions() {
		obsByName[td.Name] = td
	}
	obsReqByName := make(map[string]llm.ToolDefinition, len(obsFirstReq.Tools))
	for _, td := range obsFirstReq.Tools {
		obsReqByName[td.Name] = td
	}
	for _, want := range []string{"job_list", "job_status", "job_watch", "job_stop", "task_list", "read_transcript"} {
		if !obsTools[want] {
			t.Errorf("watch_parent observer missing upfront tool %q", want)
			continue
		}
		assertPreloadedToolDef(t, obsByName[want])
		reqTD, ok := obsReqByName[want]
		if !ok {
			t.Errorf("watch_parent observer first request missing %q", want)
			continue
		}
		assertPreloadedToolDef(t, reqTD)
	}
	assertPreloadedToolDef(t, obsByName["web_fetch"])
	assertDeferredStubDef(t, obsByName["compact_context"], "")

	// When read_transcript is denied/unregistered, observer must not advertise it.
	deniedObsCfg := SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}
	deniedObsCfg.spawn.parentSessionID = "parent"
	deniedObsCfg.spawn.depth = 1
	deniedObsCfg.spawn.parentWatchGranted = true
	deniedObsCfg.spawn.deniedToolNames = []string{"read_transcript"}
	deniedObs, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), deniedObsCfg)
	if err != nil {
		t.Fatalf("NewSession(denied observer): %v", err)
	}
	defer deniedObs.Close()
	if hasToolDef(deniedObs.ToolDefinitions(), "read_transcript") {
		t.Fatal("observer with denied read_transcript must not advertise it")
	}
}

func TestReactiveDisclosuresOnDelegateAndTimedOutShell(t *testing.T) {
	t.Parallel()
	wantJobAndTranscript := []string{
		"<system-notification>",
		`"name":"job_watch"`,
		`"name":"job_status"`,
		`"name":"job_stop"`,
		`"name":"job_list"`,
		`"name":"read_transcript"`,
	}

	t.Run("successful_delegate_discloses_once_in_steering", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(8, "child done")...))
		registerTestSessionNamer(childClient)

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

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "run two delegates", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs))
		}
		if !reflect.DeepEqual(reqs[0].Tools, reqs[1].Tools) || !reflect.DeepEqual(reqs[1].Tools, reqs[2].Tools) {
			t.Fatal("req.Tools mutated across delegate rounds")
		}
		for roundIdx, req := range reqs[:3] {
			var foundDS *llm.ToolDefinition
			for i := range req.Tools {
				if req.Tools[i].Name == "delegate_send" {
					foundDS = &req.Tools[i]
					break
				}
			}
			if foundDS == nil {
				t.Fatalf("req[%d].Tools missing delegate_send stub", roundIdx)
			}
			assertDeferredStubDef(t, *foundDS, "")
		}
		d1Out := toolResultTextForCall(reqs[1], "d1")
		if !json.Valid([]byte(d1Out)) || strings.Contains(d1Out, `"name":"job_status"`) || strings.Contains(d1Out, `"name":"delegate_send"`) {
			t.Fatalf("delegate tool_result must remain clean JSON without embedded schema: %s", d1Out)
		}

		countMatches := func(msgs []llm.Message, needle string) int {
			n := 0
			for _, m := range msgs {
				if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
					n++
				}
			}
			return n
		}
		wantDelegateDisclosed := append(slices.Clone(wantJobAndTranscript), `"name":"delegate_send"`, `"max_wait_ms"`)
		for _, want := range wantDelegateDisclosed {
			if got := countMatches(reqs[1].Messages, want); got != 1 {
				t.Errorf("after first delegate: steering messages matching %q = %d, want 1", want, got)
			}
			if got := countMatches(reqs[2].Messages, want); got != 1 {
				t.Errorf("after second delegate: steering messages matching %q = %d, want 1 (must not re-emit)", want, got)
			}
		}
	})

	t.Run("failed_delegate_does_not_disclose", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(4, "child done")...))
		registerTestSessionNamer(childClient)

		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		badRes := execToolRoundForTest(t, sess, llm.ToolCallData{
			ID:        "d-bad",
			Name:      "delegate",
			Type:      "function",
			Arguments: json.RawMessage(`{"prompt":""}`),
		})
		if !badRes.IsError {
			t.Fatalf("invalid delegate unexpectedly succeeded: %s", badRes.Output)
		}
		if msgs := sess.drainSteeringForCommunicate(); len(msgs) != 0 {
			t.Fatalf("failed delegate queued unexpected steering disclosure: %+v", msgs)
		}

		okRes := execToolRoundForTest(t, sess, llm.ToolCallData{
			ID:        "d-ok",
			Name:      "delegate",
			Type:      "function",
			Arguments: json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`),
		})
		if okRes.IsError {
			t.Fatalf("valid delegate failed: %s", okRes.Output)
		}
		msgs := sess.drainSteeringForCommunicate()
		if len(msgs) != 1 {
			t.Fatalf("steering messages after valid delegate = %d, want 1 (%+v)", len(msgs), msgs)
		}
		for _, want := range append(slices.Clone(wantJobAndTranscript), `"name":"delegate_send"`, `"max_wait_ms"`) {
			if !strings.Contains(msgs[0].Text, want) {
				t.Errorf("valid delegate steering missing %q:\n%s", want, msgs[0].Text)
			}
		}
	})

	t.Run("auto_backgrounded_and_timed_out_shell_discloses_job_controls", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:                t.TempDir(),
			DefaultCommandTimeoutMS: 100,
			MaxCommandTimeoutMS:     100,
			AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		clk := agenttest.NewFakeClock()
		sess.jobManager.SetTestHooks(jobmgr.TestHooks{Clock: clk})

		ctx := tripwireCtx(t)
		autoBGCall := llm.ToolCallData{
			ID:        "sh-auto-bg",
			Name:      "shell",
			Type:      "function",
			Arguments: idleShellJSON(`,"intent":"Testing auto-backgrounded shell disclosure"`),
		}
		resCh := make(chan tool.ExecResult, 1)
		go func() {
			resCh <- sess.execTool(ctx, autoBGCall, "")
		}()
		timerReady := make(chan struct{})
		go func() {
			clk.BlockUntil(1)
			close(timerReady)
		}()
		var res tool.ExecResult
		var gotEarly bool
		select {
		case <-timerReady:
			clk.Advance(time.Second)
		case res = <-resCh:
			gotEarly = true
		case <-ctx.Done():
			t.Fatal("shell tool neither armed block timer nor returned")
		}
		if !gotEarly {
			select {
			case res = <-resCh:
			case <-ctx.Done():
				t.Fatal("shell tool did not return after foreground timeout")
			}
		}
		if res.IsError {
			t.Fatalf("auto-backgrounded shell failed: %s", res.Output)
		}
		var st struct {
			JobID    string `json:"job_id"`
			TimedOut bool   `json:"timed_out"`
		}
		if err := json.Unmarshal(res.ToolState, &st); err != nil || st.JobID == "" || !st.TimedOut {
			t.Fatalf("auto-backgrounded ToolState = %s (err=%v), want job_id and timed_out=true", string(res.ToolState), err)
		}
		defer func() {
			_, _ = sess.jobManager.Stop(st.JobID)
			waitForShellDone(t, sess.jobManager, st.JobID)
		}()
		if err := sess.maybeDiscloseGuidesForToolRound(ctx, []llm.ToolCallData{autoBGCall}, []tool.ExecResult{res}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound(auto-bg): %v", err)
		}

		msgs := sess.drainSteeringForCommunicate()
		if len(msgs) != 1 {
			t.Fatalf("steering messages after auto-backgrounded shell = %d, want 1 (%+v)", len(msgs), msgs)
		}
		for _, want := range wantJobAndTranscript {
			if !strings.Contains(msgs[0].Text, want) {
				t.Errorf("auto-backgrounded shell steering missing %q:\n%s", want, msgs[0].Text)
			}
		}

		// TimedOut=true with JobID!="" must also disclose job control schemas even when mode is foreground.
		sessFG, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession(timed out fg): %v", err)
		}
		defer sessFG.Close()
		fgCall := llm.ToolCallData{ID: "sh-fg-to", Name: "shell", Type: "function"}
		fgRes := tool.ExecResult{
			CallID:    "sh-fg-to",
			ToolName:  "shell",
			ToolState: json.RawMessage(`{"job_id":"job_timedout_fg","mode":"foreground","timed_out":true}`),
		}
		if err := sessFG.maybeDiscloseGuidesForToolRound(ctx, []llm.ToolCallData{fgCall}, []tool.ExecResult{fgRes}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound(fg timeout): %v", err)
		}
		fgMsgs := sessFG.drainSteeringForCommunicate()
		if len(fgMsgs) != 1 {
			t.Fatalf("steering messages after timed-out foreground shell = %d, want 1 (%+v)", len(fgMsgs), fgMsgs)
		}
		for _, want := range wantJobAndTranscript {
			if !strings.Contains(fgMsgs[0].Text, want) {
				t.Errorf("timed-out foreground shell steering missing %q:\n%s", want, fgMsgs[0].Text)
			}
		}
	})
}

func TestDeferredToolSchemasRediscloseAfterCompaction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("summary of earlier turns")
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	seedNumberedSessionHistory(t, sess, 12)

	// Drive each call through result assembly so complete schema items are
	// recorded on their tool-result turns exactly as in a live round: the
	// assistant's call turn is recorded before dispatch, the way the lifecycle
	// emits it, so the history a fold sees is shaped like production's.
	runTool := func(call llm.ToolCallData) tool.ExecResult {
		t.Helper()
		assistant := schema.NewTurn(schema.TurnAssistant, agenttest.ToolCallResponse(call).Message)
		sess.recordTurn(assistant, assistant)
		sess.beginToolRound()
		results := []tool.ExecResult{sess.execTool(ctx, call, "")}
		if err := sess.persistToolResults(ctx, []llm.ToolCallData{call}, results); err != nil {
			t.Fatalf("persistToolResults(%s): %v", call.Name, err)
		}
		return results[0]
	}
	recordSteering := func() []steeringMessage {
		t.Helper()
		msgs := sess.drainSteeringForCommunicate()
		for _, msg := range msgs {
			if got := sess.consumeSteeringMessage(msg); got != steeringDelivered {
				t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
			}
		}
		return msgs
	}

	badWorktree := llm.ToolCallData{ID: "mw-bad-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	firstBad := runTool(badWorktree)
	if !firstBad.IsError || !strings.Contains(firstBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("first invalid manage_worktree missing schema disclosure: isErr=%v out=%q", firstBad.IsError, firstBad.Output)
	}
	secondBad := runTool(badWorktree)
	if strings.Contains(secondBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("pre-compaction repeat invalid manage_worktree unexpectedly re-disclosed schema: %q", secondBad.Output)
	}

	startBG := func(id string) {
		t.Helper()
		res := runTool(llm.ToolCallData{
			ID:        id,
			Name:      "shell",
			Type:      "function",
			Arguments: idleShellJSON(`,"mode":"background"`),
		})
		if res.IsError {
			t.Fatalf("background shell %s failed: %s", id, res.Output)
		}
		var st struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(res.ToolState, &st); err != nil || st.JobID == "" {
			t.Fatalf("background shell %s ToolState = %s (err=%v)", id, string(res.ToolState), err)
		}
		_, _ = sess.jobManager.Stop(st.JobID)
		waitForShellDone(t, sess.jobManager, st.JobID)
	}

	startBG("sh-pre-1")
	if msgs := recordSteering(); len(msgs) != 1 || !strings.Contains(msgs[0].Text, `"name":"job_watch"`) {
		t.Fatalf("first background shell steering = %+v, want job_watch disclosure", msgs)
	}
	startBG("sh-pre-2")
	if msgs := recordSteering(); len(msgs) != 0 {
		t.Fatalf("pre-compaction repeat background shell emitted steering = %+v, want none", msgs)
	}

	// Push the disclosure turns out of the retained tail so the fold drops
	// them. The fold supplies both the called manage_worktree schema and the
	// keyed job_watch disclosure proactively.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(ctx); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	// Drain compaction's own steering reminders before measuring post-compaction
	// disclosures.
	_ = sess.drainSteeringForCommunicate()

	// The fold proactively appends the called deferred tool's schema to
	// resident history, so the model's next call is saved before it fails.
	if notices := redisclosureTurns(sess, "manage_worktree"); len(notices) != 1 {
		t.Fatalf("post-compaction history carries %d manage_worktree redisclosure turns, want 1", len(notices))
	}
	if notices := redisclosureTurns(sess, "job_watch"); len(notices) != 1 {
		t.Fatalf("post-compaction history carries %d job_watch redisclosure turns, want 1", len(notices))
	}
	// The proactive turn already carries the schema, so the reactive refusal
	// must not attach it again.
	postBad := runTool(badWorktree)
	if !postBad.IsError {
		t.Fatalf("post-compaction invalid manage_worktree did not fail: %q", postBad.Output)
	}
	if strings.Contains(postBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("post-compaction invalid manage_worktree re-attached the schema the proactive turn already carries: %q", postBad.Output)
	}
	if repeat := runTool(badWorktree); strings.Contains(repeat.Output, `"name":"manage_worktree"`) {
		t.Fatalf("post-compaction repeat invalid manage_worktree unexpectedly re-disclosed schema: %q", repeat.Output)
	}
	startBG("sh-post-1")
	if msgs := recordSteering(); len(msgs) != 0 {
		t.Fatalf("post-compaction background shell steering = %+v, want none because job_watch schema is already visible", msgs)
	}
	startBG("sh-post-2")
	if msgs := recordSteering(); len(msgs) != 0 {
		t.Fatalf("post-compaction repeat background shell emitted steering = %+v, want none", msgs)
	}

	// An ordinary non-compacting ProcessInput turn runs request-time ManageContext
	// with actualCompaction=false and must preserve the recorded keys.
	if _, err := sess.ProcessInput(ctx, "quick follow-up", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	repeatPostBad := runTool(badWorktree)
	if strings.Contains(repeatPostBad.Output, `"name":"manage_worktree"`) {
		t.Fatalf("non-compacting turn unexpectedly cleared recorded schema keys: %q", repeatPostBad.Output)
	}
}

func TestToolRoundDisclosuresShareClassificationAcrossGuidesAndSchemas(t *testing.T) {
	t.Parallel()
	wantJobAndTranscript := []string{
		`"name":"job_watch"`,
		`"name":"job_status"`,
		`"name":"job_stop"`,
		`"name":"job_list"`,
		`"name":"read_transcript"`,
	}

	t.Run("foreground_timeout_triggers_both_guide_and_schemas_at_tool_round_seam", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:      t.TempDir(),
			AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		call := llm.ToolCallData{ID: "sh-to", Name: "shell", Type: "function", Arguments: json.RawMessage(`{"command":"sleep 10"}`)}
		res := tool.ExecResult{
			CallID:    "sh-to",
			ToolName:  "shell",
			ToolState: json.RawMessage(`{"job_id":"job_timedout_fg","mode":"foreground","timed_out":true}`),
		}
		if err := sess.maybeDiscloseGuidesForToolRound(tripwireCtx(t), []llm.ToolCallData{call}, []tool.ExecResult{res}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
		}
		// Guide activation and deferred schema disclosure must both fire from the same round classification.
		sess.mu.Lock()
		hasRunningJobsGuide := slices.ContainsFunc(sess.skills.Lifecycle().Obligations, func(o schema.SkillDeliveryObligation) bool {
			return o.Identity.Name == "running-jobs"
		})
		sess.mu.Unlock()
		if !hasRunningJobsGuide {
			t.Fatal("foreground timeout did not activate running-jobs guide at post-tool-round seam")
		}
		msgs := sess.drainSteeringForCommunicate()
		if len(msgs) != 1 {
			t.Fatalf("steering messages after foreground timeout = %d, want 1 (%+v)", len(msgs), msgs)
		}
		for _, want := range wantJobAndTranscript {
			if !strings.Contains(msgs[0].Text, want) {
				t.Errorf("foreground timeout steering missing %q:\n%s", want, msgs[0].Text)
			}
		}
	})

	t.Run("failed_shell_and_non_creating_delegate_trigger_neither_guide_nor_schemas", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		calls := []llm.ToolCallData{
			{ID: "sh-err", Name: "shell", Type: "function", Arguments: json.RawMessage(`{"command":"bad","mode":"background"}`)},
			{ID: "d-empty", Name: "delegate", Type: "function", Arguments: json.RawMessage(`{"prompt":"x"}`)},
		}
		results := []tool.ExecResult{
			{CallID: "sh-err", ToolName: "shell", IsError: true, ToolState: json.RawMessage(`{"job_id":"job_err","mode":"background"}`)},
			{CallID: "d-empty", ToolName: "delegate", Output: `{"status":"noop"}`, FullOutput: `{"status":"noop"}`},
		}
		if err := sess.maybeDiscloseGuidesForToolRound(tripwireCtx(t), calls, results); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
		}
		sess.mu.Lock()
		obligations := len(sess.skills.Lifecycle().Obligations)
		sess.mu.Unlock()
		defs, _ := sess.automaticDeferredSchemaDisclosures([]string{"job_watch"}, map[string]bool{})
		if obligations != 0 || len(defs) != 1 {
			t.Fatalf("failed shell / non-creating delegate triggered obligations=%d job_watch disclosures=%d, want 0/1", obligations, len(defs))
		}
		if msgs := sess.drainSteeringForCommunicate(); len(msgs) != 0 {
			t.Fatalf("failed shell / non-creating delegate queued steering: %+v", msgs)
		}
	})

	t.Run("disabled_guides_still_deliver_deferred_schemas_for_delegate_and_truncated_output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(4, "child done")...))
		registerTestSessionNamer(childClient)

		delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d1", Name: "delegate", Type: "function", Arguments: delArgs},
					llm.ToolCallData{ID: "art1", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Trigger artifact retention"}`)},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d2", Name: "delegate", Type: "function", Arguments: delArgs},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "done"))
			},
		)
		c.Register(adapter)

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		// Disable all bundled guides while leaving deferred tool schemas active.
		sess.mu.Lock()
		for name, entry := range sess.skills.Catalog().Entries {
			entry.Controls.DisableModelInvocation = true
			sess.skills.Catalog().Entries[name] = entry
		}
		sess.mu.Unlock()
		sess.registerTool("huge_probe", "test huge output", map[string]any{"type": "object", "properties": map[string]any{}}, func(context.Context, any) (any, error) {
			return strings.Repeat("y", 25_000), nil
		})

		if _, err := sess.ProcessInput(tripwireCtx(t), "launch delegate and read huge output with guides disabled", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs))
		}
		if got := countSkillContextEnvelopes(t, reqs[1], "running-jobs"); got != 0 {
			t.Fatalf("disabled running-jobs guide emitted %d envelopes, want 0", got)
		}
		if got := countSkillContextEnvelopes(t, reqs[1], "reading-transcripts"); got != 0 {
			t.Fatalf("disabled reading-transcripts guide emitted %d envelopes, want 0", got)
		}
		countSchemaMsgs := func(msgs []llm.Message, needle string) int {
			n := 0
			for _, m := range msgs {
				if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
					n++
				}
			}
			return n
		}
		for _, want := range wantJobAndTranscript {
			if got := countSchemaMsgs(reqs[1].Messages, want); got != 1 {
				t.Errorf("round 1 with disabled guides: schema messages matching %q = %d, want 1", want, got)
			}
			if got := countSchemaMsgs(reqs[2].Messages, want); got != 1 {
				t.Errorf("round 2 with disabled guides: schema messages matching %q = %d, want 1 (idempotent)", want, got)
			}
		}
	})

	t.Run("enabled_guides_and_schemas_agree_on_delegate_and_truncated_output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		childClient := llm.NewClient()
		childClient.Register(newFakeAdapter("openai", repeatFinalResponse(4, "child done")...))
		registerTestSessionNamer(childClient)

		delArgs := json.RawMessage(`{"prompt":"return ok","delegation_allowance":0}`)
		c := llm.NewClient()
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d1", Name: "delegate", Type: "function", Arguments: delArgs},
					llm.ToolCallData{ID: "art1", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Trigger artifact retention"}`)},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "d2", Name: "delegate", Type: "function", Arguments: delArgs},
					llm.ToolCallData{ID: "art2", Name: "huge_probe", Type: "function", Arguments: json.RawMessage(`{"intent":"Repeat artifact retention"}`)},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "done"))
			},
		)
		c.Register(adapter)

		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 2,
			NonInteractive:   true,
			TurnEndsProcess:  true,
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			testOnly:         testConfig{childClientFactory: func() *llm.Client { return childClient }},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		sess.registerTool("huge_probe", "test huge output", map[string]any{"type": "object", "properties": map[string]any{}}, func(context.Context, any) (any, error) {
			return strings.Repeat("z", 25_000), nil
		})

		if _, err := sess.ProcessInput(tripwireCtx(t), "launch delegate and read huge output", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) < 3 {
			t.Fatalf("requests = %d, want at least 3", len(reqs))
		}
		if !reflect.DeepEqual(reqs[0].Tools, reqs[1].Tools) || !reflect.DeepEqual(reqs[1].Tools, reqs[2].Tools) {
			t.Fatal("req.Tools mutated across rounds")
		}
		for _, guide := range []string{"running-jobs", "reading-transcripts"} {
			if got := countSkillContextEnvelopes(t, reqs[1], guide); got != 1 {
				t.Errorf("round 1 guide %q envelopes = %d, want 1", guide, got)
			}
			if got := countSkillContextEnvelopes(t, reqs[2], guide); got != 1 {
				t.Errorf("round 2 guide %q envelopes = %d, want 1 (idempotent)", guide, got)
			}
		}
		countSchemaMsgs := func(msgs []llm.Message, needle string) int {
			n := 0
			for _, m := range msgs {
				if m.Role == llm.RoleUser && strings.Contains(m.Text(), "<system-notification>") && strings.Contains(m.Text(), needle) {
					n++
				}
			}
			return n
		}
		for _, want := range wantJobAndTranscript {
			if got := countSchemaMsgs(reqs[1].Messages, want); got != 1 {
				t.Errorf("round 1 schema messages matching %q = %d, want 1", want, got)
			}
			if got := countSchemaMsgs(reqs[2].Messages, want); got != 1 {
				t.Errorf("round 2 schema messages matching %q = %d, want 1 (idempotent)", want, got)
			}
		}
	})
}
