package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

type structuredGrepTimeoutEnv struct {
	execenv.ExecutionEnvironment
	result execenv.StructuredGrepResult
}

func (e structuredGrepTimeoutEnv) GrepStructured(context.Context, string, string, string, bool, int, string, ...int) (execenv.StructuredGrepResult, error) {
	return e.result, nil
}

func TestNestedGrepTimeoutExposesStructuredReasonAndArtifacts(t *testing.T) {
	t.Parallel()
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for _, tc := range []struct {
		name     string
		text     string
		timedOut bool
	}{
		{name: "timeout partial", text: searchresult.WithNotes("big.go:1:hit", searchresult.GrepTimeoutNote), timedOut: true},
		{name: "ordinary cap", text: "big.go:1:hit", timedOut: false},
		{name: "newline tail record mentions timeout note", text: searchresult.WithNotes("big.go:1:hit",
			"the last 1 records collected before the search stopped:\n/tmp/name\n"+searchresult.GrepTimeoutNote+"\nfile.txt\x001:hit"), timedOut: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := structuredGrepTimeoutEnv{
				ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
				result: execenv.StructuredGrepResult{
					Text:      tc.text,
					Rows:      []execenv.StructuredGrepRow{{Path: "big.go", Line: 1, Text: "hit"}},
					Truncated: true,
				},
			}
			sess := newSession(t, withEnv(env), withConfig(SessionConfig{
				CodeMode:       true,
				ToolMode:       ToolModeCodeModeOnly,
				codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
				artifactStore:  store,
			}))
			host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-grep-timeout", "cell-grep-timeout", &codemode.NestedCallScheduler{})
			got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
				CallID: "grep-timeout-" + tc.name,
				Name:   "grep",
				Args:   json.RawMessage(`{"pattern":"hit","intent":"Testing structured grep timeout"}`),
			})
			if !got.OK {
				t.Fatalf("ExecTool(grep) failed: code=%q msg=%q", got.ErrorCode, got.ErrorMessage)
			}
			valMap, ok := got.Value.(map[string]any)
			if !ok {
				t.Fatalf("got.Value type = %T, want map[string]any", got.Value)
			}
			if valMap["timed_out"] != tc.timedOut {
				t.Fatalf("timed_out = %#v, want %v", valMap["timed_out"], tc.timedOut)
			}
			if valMap["truncated"] != true {
				t.Fatalf("truncated = %#v, want true", valMap["truncated"])
			}
			matches, ok := valMap["matches"].([]tool.GrepMatch)
			if !ok || len(matches) != 1 || matches[0].Path != "big.go" || matches[0].Line != 1 || matches[0].Text != "hit" {
				t.Fatalf("matches = %#v, want one big.go:1 hit", valMap["matches"])
			}
			if got.ArtifactRef == "" || valMap["artifactRef"] != got.ArtifactRef {
				t.Fatalf("artifactRef = %q, value artifactRef = %#v; want retained artifact reference", got.ArtifactRef, valMap["artifactRef"])
			}
		})
	}
}

func TestCleanHybridCachedToolDescAndZeroInstructionsBloat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)
	agentsDoc := filepath.Join(t.TempDir(), "no-personal-AGENTS.md")

	makeSession := func(cfg SessionConfig) (*Session, *llm.Request) {
		c := llm.NewClient()
		var captured llm.Request
		c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
			captured = req
			return agenttest.FinalResponse("ok")
		}))
		cfg.StateDir = t.TempDir()
		cfg.MaxSubagentDepth = 2
		cfg.TurnEndsProcess = true
		cfg.AgentsDocPath = agentsDoc
		cfg.CommitProvenance = "off"
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		if _, err := sess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		return sess, &captured
	}

	findTool := func(defs []llm.ToolDefinition, name string) *llm.ToolDefinition {
		for i := range defs {
			if defs[i].Name == name {
				return &defs[i]
			}
		}
		return nil
	}

	baseSess, baseReq := makeSession(SessionConfig{CodeMode: false})
	hybridSess, hybridReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})
	cmSess, cmReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})
	directSess, directReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeDirect,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})

	hybridRunCode := findTool(hybridReq.Tools, "run_code")
	if hybridRunCode == nil {
		t.Fatalf("hybrid Turn-1 req.Tools missing run_code: %v", toolNamesFromDefinitions(hybridReq.Tools))
	}
	assertPreloadedToolDef(t, *hybridRunCode)
	assertParamsRequireIntent(t, "hybrid run_code", hybridRunCode.Parameters)
	if hybridSess.isDeferredTool("run_code") {
		t.Fatal("hybridSess.isDeferredTool(\"run_code\") = true, want false (upfront disclosure)")
	}

	// All core main built-ins remain preloaded alongside run_code in hybrid mode.
	wireNames := toolNameSetFromDefinitions(hybridReq.Tools)
	for _, want := range []string{"read_file", "apply_patch", "exec_command", "delegate", "web_fetch", "run_code", "communicate"} {
		if !wireNames[want] {
			t.Errorf("hybrid req.Tools missing %q: %v", want, toolNamesFromDefinitions(hybridReq.Tools))
		}
	}

	// Guidance lives inside cached req.Tools (run_code.Description), not uncached launch instructions.
	cmRunCode := findTool(cmReq.Tools, "run_code")
	if cmRunCode == nil {
		t.Fatalf("code_mode_only Turn-1 req.Tools missing run_code: %v", toolNamesFromDefinitions(cmReq.Tools))
	}
	if len(hybridRunCode.Description) == 0 || len(hybridRunCode.Description) >= 650 {
		t.Errorf("hybrid run_code description len = %d, want compact cached description (1..649 bytes)", len(hybridRunCode.Description))
	}
	if len(cmRunCode.Description) <= len(hybridRunCode.Description) {
		t.Errorf("code_mode_only run_code description (%d B) should carry fuller API reference than hybrid (%d B)", len(cmRunCode.Description), len(hybridRunCode.Description))
	}

	stripScratchLine := func(p string) string {
		lines := strings.Split(p, "\n")
		out := lines[:0]
		for _, l := range lines {
			if strings.HasPrefix(l, "Scratch ($EVENER_SCRATCH_DIR):") {
				continue
			}
			out = append(out, l)
		}
		return strings.Join(out, "\n")
	}

	basePrompt, _, _ := baseSess.renderSystemPrompt(baseSess.currentEnv())
	baseStripped := stripScratchLine(basePrompt)
	// The reader sentence is the one sanctioned difference: a code_mode_only
	// session rejects the plain read_transcript call, so its bullet words the
	// run_code route instead. Every other byte must match the base prompt,
	// and the swap must never grow the prompt.
	directReader := "retains the output for `read_transcript(transcript_ref=\"job:<job_id>\", output_match=..., context_lines=N)`"
	nestedReader := "retains the output for run_code's `tools.read_transcript`"
	for label, sess := range map[string]*Session{"hybrid": hybridSess, "code_mode_only": cmSess, "direct": directSess} {
		// The prompt names the day its session started, and midnight may pass
		// between two starts.
		sess.envInfo.Today = baseSess.envInfo.Today
		gotPrompt, _, _ := sess.renderSystemPrompt(sess.currentEnv())
		gotStripped := stripScratchLine(gotPrompt)
		if len(gotStripped) > len(baseStripped) {
			t.Errorf("%s Turn-1 system prompt grew over CodeMode=false (base=%d B, %s=%d B)", label, len(baseStripped), label, len(gotStripped))
		}
		if strings.Replace(gotStripped, nestedReader, directReader, 1) != baseStripped {
			t.Errorf("%s Turn-1 system prompt differed from CodeMode=false (base=%d B, %s=%d B)", label, len(basePrompt), label, len(gotPrompt))
		}
	}

	for label, req := range map[string]*llm.Request{"base": baseReq, "direct": directReq} {
		if toolNameSetFromDefinitions(req.Tools)["run_code"] {
			t.Errorf("%s session unexpectedly advertised run_code", label)
		}
	}
}

// The code catalog serves the nested surface: the registry's shell seed
// carries the direct read_transcript recipe, which the code_mode_only
// interface rejects, so the catalog's shell entry words the bridge route
// instead — and a session with no reader keeps the bare fact.
func TestCodeCatalogShellSummaryRoutesTheNestedReader(t *testing.T) {
	t.Parallel()
	codeMode := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	entry, ok := codeMode.buildCodeCatalog().Resolve("shell")
	if !ok {
		t.Fatal("code_mode_only catalog must list shell")
	}
	if !strings.Contains(entry.Summary, "tools.read_transcript({") {
		t.Errorf("the nested surface's shell summary must route the reader through run_code's bridge call: %q", entry.Summary)
	}
	for _, want := range []string{"transcript_ref", "output_match"} {
		if !strings.Contains(entry.Summary, want) {
			t.Errorf("the bridge call must name %s: %q", want, entry.Summary)
		}
	}
	if strings.Contains(entry.Summary, "read_transcript(output_match=") {
		t.Errorf("the nested surface's summary must not teach the direct call the surface rejects: %q", entry.Summary)
	}

	codeMode.reg.Remove("read_transcript")
	entry, ok = codeMode.buildCodeCatalog().Resolve("shell")
	if !ok {
		t.Fatal("code_mode_only catalog must still list shell without the reader")
	}
	if strings.Contains(entry.Summary, "read_transcript") {
		t.Errorf("a session with no reader must get the bare retention fact: %q", entry.Summary)
	}
}

// A hybrid session serves run_code beside the direct tools, and the catalog
// is what a cell's tools.describe shows. Inside a cell the reader exists
// only as tools.read_transcript, so the shell entry must word the bridge
// route there too, not the direct recipe the cell cannot call.
func TestCodeCatalogHybridShellSummaryRoutesTheNestedReader(t *testing.T) {
	t.Parallel()
	hybrid := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	entry, ok := hybrid.buildCodeCatalog().Resolve("shell")
	if !ok {
		t.Fatal("hybrid catalog must list shell")
	}
	if !strings.Contains(entry.Summary, "tools.read_transcript({") {
		t.Errorf("run_code's catalog must route the reader through the bridge call: %q", entry.Summary)
	}
	if strings.Contains(entry.Summary, "read_transcript(transcript_ref=") {
		t.Errorf("the catalog must not teach the direct call a cell cannot make: %q", entry.Summary)
	}
}

func TestCleanHybridPartitionsMCPToolsIntoRunCodeOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)

	registerFakeMCP := func(t *testing.T, sess *Session, count int) {
		t.Helper()
		sess.mu.Lock()
		for i := range count {
			name := "mcp__demo__op_" + string(rune('a'+i))
			def := llm.ToolDefinition{
				Name:        name,
				Description: "synthetic MCP operation",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			}
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: def,
				ReadOnly:   true,
				Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
					return tool.ExecResult{
						Output:          `{"ok":true}`,
						StructuredValue: map[string]any{"ok": true, "op": name},
					}, nil
				},
			}); err != nil {
				sess.mu.Unlock()
				t.Fatalf("Register %s: %v", name, err)
			}
			sess.mcpTools = append(sess.mcpTools, def)
		}
		sess.rebuildToolDefsCache()
		sess.mu.Unlock()
	}

	hybridSess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	registerFakeMCP(t, hybridSess, 16)

	// Hybrid omits MCP tools from direct req.Tools while keeping them executable inside run_code.
	hybridWire := toolNameSetFromDefinitions(hybridSess.ToolDefinitions())
	if hybridWire["mcp__demo__op_a"] {
		t.Fatalf("hybrid direct req.Tools unexpectedly exposed MCP tool mcp__demo__op_a")
	}
	if !hybridWire["run_code"] || !hybridWire["read_file"] {
		t.Fatalf("hybrid direct req.Tools missing core tools: %v", toolNamesFromDefinitions(hybridSess.ToolDefinitions()))
	}
	// Hybrid run_code description must advertise the registered <server>__<tool> naming scheme, not tools.mcp__*.
	for _, td := range hybridSess.ToolDefinitions() {
		if td.Name == "run_code" {
			if strings.Contains(td.Description, "tools.mcp__*") || !strings.Contains(td.Description, "tools.<server>__<tool>") {
				t.Fatalf("hybrid run_code description = %q, want tools.<server>__<tool> (not tools.mcp__*)", td.Description)
			}
		}
	}
	// Register an MCP server named "job" alongside built-in job_* tools and verify buildCodeCatalog populates Namespace.
	jobMCPTool := llm.ToolDefinition{Name: "job__submit", Description: "Submit MCP job", Parameters: map[string]any{"type": "object"}}
	if err := hybridSess.reg.Register(tool.RegisteredTool{
		Definition: jobMCPTool,
		Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
	}); err != nil {
		t.Fatalf("register job__submit: %v", err)
	}
	hybridSess.mu.Lock()
	hybridSess.mcpTools = append(hybridSess.mcpTools, jobMCPTool)
	hybridSess.mu.Unlock()
	jobNSResults := hybridSess.buildCodeCatalog().Search("", 2, "job")
	if len(jobNSResults) != 1 || jobNSResults[0].Name != "job__submit" {
		t.Fatalf("buildCodeCatalog().Search('', 2, 'job') = %+v, want only [job__submit] (not built-in job_* tools)", jobNSResults)
	}
	host := hybridSess.newCodeBridgeHost(tripwireCtx(t), "outer-mcp-1", "cell-mcp-1", &codemode.NestedCallScheduler{})
	mcpRes := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-mcp-1",
		Name:   "mcp__demo__op_a",
		Args:   json.RawMessage(`{}`),
	})
	if !mcpRes.OK {
		t.Fatalf("nested MCP call inside run_code failed: code=%q msg=%q", mcpRes.ErrorCode, mcpRes.ErrorMessage)
	}

	// Outer tool_search misses on partitioned MCP tools in hybrid mode must point to run_code.
	tsByName, err := hybridSess.execToolSearch(tripwireCtx(t), hybridSess.currentEnv(), map[string]any{"names": []any{"mcp__demo__op_a"}})
	if err != nil {
		t.Fatalf("execToolSearch(names): %v", err)
	}
	if sr, ok := tsByName.(tool.StateResult); !ok || !strings.Contains(sr.Output, "run_code") {
		t.Fatalf("hybrid tool_search(names=mcp__demo__op_a) = %#v, want output mentioning run_code", tsByName)
	}
	tsByQuery, err := hybridSess.execToolSearch(tripwireCtx(t), hybridSess.currentEnv(), map[string]any{"query": "demo"})
	if err != nil {
		t.Fatalf("execToolSearch(query): %v", err)
	}
	if sr, ok := tsByQuery.(tool.StateResult); !ok || !strings.Contains(sr.Output, "run_code") {
		t.Fatalf("hybrid tool_search(query=demo) = %#v, want output mentioning run_code", tsByQuery)
	}

	// >=15 MCP tools must not auto-inject any guide skill onto Turn 2.
	if err := hybridSess.maybeDiscloseGuidesForToolRound(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "c1", Name: "read_file"}},
		[]tool.ExecResult{{ToolName: "read_file", CallID: "c1", Output: "ok"}},
	); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
	}
	hybridSess.mu.Lock()
	hasCodeModeObl := slices.ContainsFunc(hybridSess.skillLifecycle.Obligations, func(o schema.SkillDeliveryObligation) bool {
		return o.Identity.Name == "using-code-mode"
	})
	hybridSess.mu.Unlock()
	if hasCodeModeObl {
		t.Fatal("hybrid session unexpectedly auto-disclosed using-code-mode on >=15 MCP tools")
	}

	// Direct mode and CodeMode=false keep MCP tools on the direct surface.
	for label, cfg := range map[string]SessionConfig{
		"direct": {CodeMode: true, ToolMode: ToolModeDirect, codeWorkerPool: newTestCodeWorkerPoolStub(t, nil)},
		"off":    {CodeMode: false},
	} {
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(cfg))
		registerFakeMCP(t, sess, 2)
		wire := toolNameSetFromDefinitions(sess.ToolDefinitions())
		if !wire["mcp__demo__op_a"] {
			t.Errorf("%s mode unexpectedly hid MCP tool mcp__demo__op_a from direct req.Tools", label)
		}
	}

	// A restored hybrid delegate whose tool ceiling includes an MCP tool and excludes
	// run_code must keep its authorized MCP tools directly discoverable and callable,
	// without emitting a run_code hint from tool_search.
	delegateNoRunCode := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	registerFakeMCP(t, delegateNoRunCode, 2)
	delegateNoRunCode.mu.Lock()
	delegateNoRunCode.reg.Remove("run_code")
	delegateNoRunCode.rebuildToolDefsCache()
	delegateNoRunCode.mu.Unlock()

	dlgWire := toolNameSetFromDefinitions(delegateNoRunCode.ToolDefinitions())
	if dlgWire["run_code"] {
		t.Fatal("delegate without run_code unexpectedly advertised run_code")
	}
	if !dlgWire["mcp__demo__op_a"] {
		t.Fatalf("hybrid delegate without run_code lost authorized MCP tool mcp__demo__op_a: %v", toolNamesFromDefinitions(delegateNoRunCode.ToolDefinitions()))
	}
	dlgSearchHit, err := delegateNoRunCode.execToolSearch(tripwireCtx(t), delegateNoRunCode.currentEnv(), map[string]any{"names": []any{"mcp__demo__op_a"}})
	if err != nil {
		t.Fatalf("execToolSearch(mcp__demo__op_a): %v", err)
	}
	if sr, ok := dlgSearchHit.(tool.StateResult); !ok || sr.IsError || !strings.Contains(sr.Output, "mcp__demo__op_a") {
		t.Fatalf("delegate without run_code tool_search(mcp__demo__op_a) = %#v, want schema discovery", dlgSearchHit)
	}
	dlgSearchMiss, err := delegateNoRunCode.execToolSearch(tripwireCtx(t), delegateNoRunCode.currentEnv(), map[string]any{"names": []any{"no_such_tool"}})
	if err != nil {
		t.Fatalf("execToolSearch(no_such_tool): %v", err)
	}
	if sr, ok := dlgSearchMiss.(tool.StateResult); ok && strings.Contains(sr.Output, "run_code") {
		t.Fatalf("delegate without run_code emitted misleading run_code hint: %q", sr.Output)
	}
}

func TestRunCodeNestedCallsTriggerDynamicGuideDisclosures(t *testing.T) {
	t.Parallel()

	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))

	hasObligation := func(name string) bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return slices.ContainsFunc(sess.skillLifecycle.Obligations, func(o schema.SkillDeliveryObligation) bool {
			return o.Identity.Name == name && o.Route == "auto_disclosure"
		})
	}

	res := tool.ExecResult{
		ToolName: "run_code",
		CallID:   "rc-1",
		Output:   `{"ref":"artifact:01TESTARTIFACT"}`,
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID: "rc-1",
			ToolCalls: []schema.CodeToolCallRecord{
				{Tool: "shell", OK: true, LaunchedHandle: "job_bg_1"},
				{Tool: "manage_worktree", OK: true},
				{Tool: "delegate", OK: true},
			},
		},
	}

	if err := sess.maybeDiscloseGuidesForToolRound(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "rc-1", Name: "run_code"}},
		[]tool.ExecResult{res},
	); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound(run_code): %v", err)
	}

	for _, want := range []string{
		skill.RunningJobsSkillName,
		skill.ReadingTranscriptsSkillName,
		skill.UsingWorktreesSkillName,
	} {
		if !hasObligation(want) {
			t.Errorf("run_code nested calls failed to admit auto_disclosure for %q", want)
		}
	}
}

func TestNestedStructuredToolResultPreservesArtifactRef(t *testing.T) {
	t.Parallel()
	store, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		artifactStore:  store,
	}))

	// Register a structured tool whose output exceeds its ToolOutputLimit so
	// retainToolArtifact stores an artifact and returns a non-empty artifactRef.
	bigOut := strings.Repeat("line of output\n", 400)
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "big_structured_probe",
			Description: "test structured tool producing large output",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		ReadOnly: true,
		Limit:    schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncHeadTail},
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
			return tool.ExecResult{
				Output:            bigOut[:200],
				FullOutput:        bigOut,
				RecoverableOutput: bigOut,
				Truncated:         true,
				StructuredValue:   map[string]any{"stdout": bigOut[:200], "exit_code": 0, "truncated": true},
			}, nil
		},
	}); err != nil {
		t.Fatalf("Register big_structured_probe: %v", err)
	}

	host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-1", "cell-1", &codemode.NestedCallScheduler{})
	got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-1",
		Name:   "big_structured_probe",
		Args:   json.RawMessage(`{}`),
	})
	if !got.OK {
		t.Fatalf("ExecTool failed: code=%q msg=%q", got.ErrorCode, got.ErrorMessage)
	}
	if got.ArtifactRef == "" {
		t.Fatal("expected non-empty ArtifactRef on oversized nested tool result")
	}
	valMap, ok := got.Value.(map[string]any)
	if !ok {
		t.Fatalf("got.Value type = %T, want map[string]any", got.Value)
	}
	if valMap["artifactRef"] != got.ArtifactRef {
		t.Fatalf("valMap[\"artifactRef\"] = %v, want %q", valMap["artifactRef"], got.ArtifactRef)
	}
}

func TestNestedForegroundShellDoesNotTriggerRunningJobsDisclosure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))

	// A foreground shell whose output exceeds the inline window retains a job_id
	// even though it completes cleanly in-band; that settled foreground job must
	// not set LaunchedHandle or trigger a running-jobs auto-disclosure.
	args, _ := json.Marshal(map[string]any{"command": "seq 1 400", "intent": "Running foreground command with retained output"})
	out := sess.execNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-fg-1", "cell-fg-1", nil, NestedToolRequest{
		CallID: "inner-fg-1",
		Tool:   "shell",
		Args:   args,
	})
	if !out.OK {
		t.Fatalf("nested foreground shell failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
	}
	if out.LaunchedHandle != "" || out.Record.LaunchedHandle != "" {
		t.Fatalf("settled foreground shell set LaunchedHandle=%q (record=%q), want empty", out.LaunchedHandle, out.Record.LaunchedHandle)
	}

	res := tool.ExecResult{
		ToolName: "run_code",
		CallID:   "outer-fg-1",
		Output:   "settled-fg",
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID: "outer-fg-1",
			ToolCalls:   []schema.CodeToolCallRecord{out.Record},
		},
	}
	if err := sess.maybeDiscloseGuidesForToolRound(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "outer-fg-1", Name: "run_code"}},
		[]tool.ExecResult{res},
	); err != nil {
		t.Fatalf("maybeDiscloseGuidesForToolRound: %v", err)
	}
	sess.mu.Lock()
	hasRunningJobs := slices.ContainsFunc(sess.skillLifecycle.Obligations, func(o schema.SkillDeliveryObligation) bool {
		return o.Identity.Name == skill.RunningJobsSkillName
	})
	sess.mu.Unlock()
	if hasRunningJobs {
		t.Fatalf("settled foreground nested shell spuriously admitted %q auto-disclosure", skill.RunningJobsSkillName)
	}
}

func TestNestedShellResultOmitsDuplicateTextMirrorAtJSBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))

	host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-sh-1", "cell-sh-1", &codemode.NestedCallScheduler{})
	args, _ := json.Marshal(map[string]any{"command": "echo dedup-probe", "intent": "Probing shell return shape"})
	got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-sh-1",
		Name:   "shell",
		Args:   args,
	})
	if !got.OK {
		t.Fatalf("ExecTool(shell) failed: code=%q msg=%q", got.ErrorCode, got.ErrorMessage)
	}
	valMap, ok := got.Value.(map[string]any)
	if !ok {
		t.Fatalf("got.Value type = %T, want map[string]any", got.Value)
	}
	output, _ := valMap["output"].(string)
	if !strings.Contains(output, "dedup-probe") {
		t.Fatalf("valMap[output] = %q, want output containing dedup-probe", output)
	}
	if _, hasText := valMap["text"]; hasText {
		t.Fatalf("JS bridge shell value duplicated output into enumerable \"text\" key: keys=%v", valMap)
	}
	if _, hasStdout := valMap["stdout"]; hasStdout {
		t.Fatalf("streaming shell value fabricated stdout on combined pipe: keys=%v", valMap)
	}
	if _, hasStderr := valMap["stderr"]; hasStderr {
		t.Fatalf("streaming shell value fabricated stderr on combined pipe: keys=%v", valMap)
	}
}

func TestReadFileStructuredValue_SetsNumberedFlagForHugeUnnumberedTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "huge.log")
	// Exceed execenv.ReadTotalLinesScanCap (2 MiB) so negative offset emits unnumbered tail.
	var sb strings.Builder
	padLine := strings.Repeat("x", 100) + "\n"
	for sb.Len() <= 2*1024*1024+4096 {
		sb.WriteString(padLine)
	}
	sb.WriteString("12:34:56 INFO started\n23:59:59 WARN done\n")
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	env := execenv.NewLocalExecutionEnvironment(dir)
	sess := newSession(t, withEnv(env))

	// 1. Negative offset on >2 MiB file -> unnumbered tail (numbered=false).
	tailArgs, _ := json.Marshal(map[string]any{"file_path": logPath, "offset": -2})
	tailRes := sess.reg.ExecuteCall(tripwireCtx(t), env, llm.ToolCallData{
		ID:        "rf-tail",
		Name:      "read_file",
		Arguments: tailArgs,
	})
	if tailRes.IsError {
		t.Fatalf("read_file tail failed: %s", tailRes.Output)
	}
	tailSV, ok := tailRes.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("tail StructuredValue = %T, want map[string]any", tailRes.StructuredValue)
	}
	if numbered, has := tailSV["numbered"].(bool); !has || numbered {
		t.Fatalf("tail StructuredValue[numbered] = %#v (has=%v), want false", tailSV["numbered"], has)
	}
	if tailSV["header_lines"] != 1 || tailSV["shown_lines"] != 2 {
		t.Fatalf("tail StructuredValue header_lines=%#v shown_lines=%#v, want 1 and 2", tailSV["header_lines"], tailSV["shown_lines"])
	}

	// 2. Positive offset window -> numbered lines with start_line/end_line.
	headArgs, _ := json.Marshal(map[string]any{"file_path": logPath, "offset": 1, "limit": 2})
	headRes := sess.reg.ExecuteCall(tripwireCtx(t), env, llm.ToolCallData{
		ID:        "rf-head",
		Name:      "read_file",
		Arguments: headArgs,
	})
	if headRes.IsError {
		t.Fatalf("read_file head failed: %s", headRes.Output)
	}
	headSV, ok := headRes.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("head StructuredValue = %T, want map[string]any", headRes.StructuredValue)
	}
	if numbered, has := headSV["numbered"].(bool); !has || !numbered {
		t.Fatalf("head StructuredValue[numbered] = %#v (has=%v), want true", headSV["numbered"], has)
	}
	if headSV["start_line"] != 1 || headSV["end_line"] != 2 {
		t.Fatalf("head start_line/end_line = %v/%v, want 1/2", headSV["start_line"], headSV["end_line"])
	}
}
