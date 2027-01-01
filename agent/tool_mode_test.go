package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/registry"
)

func newTestCodeWorkerPoolStub(t *testing.T, script func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error)) *codemode.WorkerPool {
	t.Helper()
	const buildID = "tool-mode-test-worker"
	if script == nil {
		script = func(epoch uint64, evalFrame codemodewire.Frame, _ *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
				OK:     true,
				Result: json.RawMessage(`{"ok":true}`),
			})
			_ = send(done)
		}
	}
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		BuildID: buildID,
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return spawnAgentTestCodeWorker(buildID, script), nil
		},
	})
	t.Cleanup(pool.Close)
	return pool
}

func TestToolMode_HybridDisclosesRunCodeAndGuideAtLaunchWhileDirectMatchesBase(t *testing.T) {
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

	baseSess, baseReq := makeSession(SessionConfig{CodeMode: false})
	hybridSess, hybridReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       "", // defaults to hybrid
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})

	stripScratchLine := func(s string) string {
		lines := strings.Split(s, "\n")
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			if strings.HasPrefix(line, "Scratch ($EVENER_SCRATCH_DIR):") {
				continue
			}
			out = append(out, line)
		}
		return strings.Join(out, "\n")
	}

	// run_code must be preloaded in full upfront in hybrid mode, and using-code-mode preloaded at launch.
	var runCodeDef *llm.ToolDefinition
	for i := range hybridReq.Tools {
		if hybridReq.Tools[i].Name == "run_code" {
			runCodeDef = &hybridReq.Tools[i]
			break
		}
	}
	if runCodeDef == nil {
		t.Fatalf("hybrid Turn-1 req.Tools missing run_code: %v", toolNamesFromDefinitions(hybridReq.Tools))
	}
	assertPreloadedToolDef(t, *runCodeDef)
	assertParamsRequireIntent(t, "hybrid run_code", runCodeDef.Parameters)
	if hybridSess.isDeferredTool("run_code") {
		t.Fatal("hybridSess.isDeferredTool(\"run_code\") = true, want false")
	}

	// ToolMode="direct" omits run_code from direct wire advertisement and matches CodeMode=false Turn-1 prompt.
	directSess, directReq := makeSession(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeDirect,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})
	// The prompt names the day its session started, and midnight may pass
	// between the two starts.
	directSess.envInfo.Today = baseSess.envInfo.Today
	basePrompt, _, _ := baseSess.renderSystemPrompt(baseSess.currentEnv())
	directPrompt, _, _ := directSess.renderSystemPrompt(directSess.currentEnv())
	if stripScratchLine(basePrompt) != stripScratchLine(directPrompt) {
		t.Fatalf("ToolModeDirect Turn-1 system prompt differed from CodeMode=false (base=%d bytes, direct=%d bytes)", len(basePrompt), len(directPrompt))
	}
	directWire := toolNameSetFromDefinitions(directReq.Tools)
	if directWire["run_code"] {
		t.Fatalf("direct mode req.Tools unexpectedly advertised run_code: %v", toolNamesFromDefinitions(directReq.Tools))
	}
	for _, want := range []string{"communicate", "read_file", "exec_command"} {
		if !directWire[want] {
			t.Errorf("direct mode req.Tools missing %q: %v", want, toolNamesFromDefinitions(directReq.Tools))
		}
	}
	_ = baseReq
}

func TestToolMode_CodeModeOnlyEnforcesDirectDispatchAllowsGoalAndImageAndSuppressesOuterWebSearch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)

	// Create a real PNG image for image(mediaRef) forwarding test.
	imgPath := filepath.Join(dir, "pixel.png")
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := os.WriteFile(imgPath, pngBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("WriteFile png: %v", err)
	}

	pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
		// Inside run_code: call tools.read_file on pixel.png, then image(mediaRef).
		readArgs, _ := json.Marshal(map[string]any{
			"name": "read_file",
			"args": map[string]any{"file_path": imgPath},
		})
		hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, "hc-read", codemodewire.HostCallPayload{
			Method: "tool",
			Args:   readArgs,
		})
		_ = send(hc1)
		resp1, err := fr.ReadFrame()
		if err != nil {
			return
		}
		var r1 codemodewire.HostResponsePayload
		_ = codemodewire.DecodePayload(resp1, &r1)
		var valMap map[string]any
		_ = json.Unmarshal(r1.Result, &valMap)
		mediaRef, _ := valMap["mediaRef"].(string)

		imgArgs, _ := json.Marshal(map[string]any{"mediaRef": mediaRef})
		hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, "hc-img", codemodewire.HostCallPayload{
			Method: "image",
			Args:   imgArgs,
		})
		_ = send(hc2)
		_, _ = fr.ReadFrame()

		done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
			OK:     true,
			Result: json.RawMessage(`{"forwarded":true}`),
		})
		_ = send(done)
	})

	// Build an OpenAI Responses profile with SupportsWebSearch=true and wire-mapped tool names.
	baseProf := NewOpenAIProfile("gpt-5.2")
	resolved := baseProf.Resolved()
	wsTrue := true
	ctxWin := 128_000
	resolved.Protocol = registry.ProtocolOpenAIResponses
	resolved.Surface = "openai"
	resolved.Caps.WebSearch = &wsTrue
	resolved.Caps.ContextWindow = &ctxWin
	prof := baseProf.WithResolved(resolved)

	var mu sync.Mutex
	var capturedReqs []llm.Request
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai",
		func(req llm.Request) llm.Response {
			mu.Lock()
			capturedReqs = append(capturedReqs, req)
			mu.Unlock()
			// Round 0: model attempts a hidden direct read_file call + a valid run_code call with image().
			return llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "direct-hidden-read",
								Name:      "read_file",
								Type:      "function",
								Arguments: json.RawMessage(`{"file_path":"` + imgPath + `","intent":"direct read"}`),
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "valid-run-code",
								Name:      "run_code",
								Type:      "function",
								Arguments: json.RawMessage(`{"code":"return 1","intent":"forward image via run_code"}`),
							},
						},
					},
				},
				Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
			}
		},
		func(req llm.Request) llm.Response {
			mu.Lock()
			capturedReqs = append(capturedReqs, req)
			mu.Unlock()
			// Complete the active goal and communicate to end the turn cleanly.
			return llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "complete-goal",
								Name:      "update_goal",
								Type:      "function",
								Arguments: json.RawMessage(`{"status":"complete","intent":"mark goal complete"}`),
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "final-comm",
								Name:      "communicate",
								Type:      "function",
								Arguments: json.RawMessage(`{"content":"done","next":"send_and_end_turn"}`),
							},
						},
					},
				},
				Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
			}
		},
	))

	sess, err := NewSession(c, withTestSessionNamer(c, prof), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		CodeMode:         true,
		ToolMode:         ToolModeCodeModeOnly,
		codeWorkerPool:   pool,
		MaxSubagentDepth: 2,
		Manager:          true,
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "cm-only-proj",
		VisionModel:      "off",
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Configure a goal so update_goal joins the direct control set.
	if _, err := sess.SetGoal(tripwireCtx(t), "verify code_mode_only"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect pixel", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	mu.Lock()
	reqs := append([]llm.Request(nil), capturedReqs...)
	mu.Unlock()
	if len(reqs) < 2 {
		t.Fatalf("expected >=2 model requests, got %d", len(reqs))
	}
	req0 := reqs[0]

	// 1. Outer req.WebSearch must be suppressed in code_mode_only.
	if req0.WebSearch {
		t.Fatal("req.WebSearch = true in code_mode_only, want false")
	}

	// 2. req.Tools must contain ONLY run_code + direct control/lifecycle tools, no tool_search, no read_file/exec_command.
	wireSet := toolNameSetFromDefinitions(req0.Tools)
	for _, want := range []string{"run_code", "communicate", "update_goal", "compact_context", "use_skill"} {
		if !wireSet[want] {
			t.Errorf("code_mode_only req.Tools missing direct tool %q; got %v", want, toolNamesFromDefinitions(req0.Tools))
		}
	}
	for _, hidden := range []string{"tool_search", "read_file", "exec_command", "write_file", "apply_patch", "grep_files", "find_files", "delegate"} {
		if wireSet[hidden] {
			t.Errorf("code_mode_only req.Tools unexpectedly exposed hidden tool %q; got %v", hidden, toolNamesFromDefinitions(req0.Tools))
		}
	}
	for _, td := range req0.Tools {
		if td.Name == "communicate" {
			continue
		}
		assertPreloadedToolDef(t, td)
		assertParamsRequireIntent(t, "code_mode_only "+td.Name, td.Parameters)
	}

	// 3. Direct hidden read_file call was rejected pre-execution, and suggestions must not name hidden tools;
	//    run_code call succeeded and forwarded PNG ImageData.
	var hiddenRes, codeRes *llm.ToolResultData
	sess.mu.Lock()
	for _, turn := range sess.history {
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, p := range turn.Message.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil {
				continue
			}
			switch p.ToolResult.ToolCallID {
			case "direct-hidden-read":
				tr := *p.ToolResult
				hiddenRes = &tr
			case "valid-run-code":
				tr := *p.ToolResult
				codeRes = &tr
			}
		}
	}
	sess.mu.Unlock()
	if hiddenRes == nil || !hiddenRes.IsError || !hiddenRes.PrevalOnly {
		t.Fatalf("direct hidden read_file result = %+v, want IsError=true PrevalOnly=true", hiddenRes)
	}
	hiddenOut, _ := hiddenRes.Content.(string)
	for _, leaked := range []string{"write_file", "apply_patch", "exec_command", "grep_files", "find_files"} {
		if strings.Contains(hiddenOut, leaked) {
			t.Errorf("unknown-tool error for hidden tool leaked non-direct tool %q: %s", leaked, hiddenOut)
		}
	}
	if codeRes == nil || codeRes.IsError || len(codeRes.ImageData) == 0 || codeRes.ImageMediaType != "image/png" {
		t.Fatalf("run_code image forwarding result = %+v, want IsError=false with image/png bytes", codeRes)
	}

	// 4. Direct update_goal succeeds when goal is configured.
	ugRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
		ID:        "direct-update-goal",
		Name:      "update_goal",
		Type:      "function",
		Arguments: json.RawMessage(`{"status":"complete","intent":"mark goal complete"}`),
	}, "")
	if ugRes.IsError {
		t.Fatalf("direct update_goal failed in code_mode_only: %+v", ugRes)
	}

	// 5. Late MCP connection: tool registers in s.reg and code catalog, stays off direct wire in code_mode_only.
	lateTool := llm.ToolDefinition{
		Name:        "mcp_late__ping",
		Description: "Late MCP ping tool",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
	}
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: lateTool,
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "pong", nil
		},
	}); err != nil {
		t.Fatalf("register late MCP tool: %v", err)
	}
	sess.mu.Lock()
	sess.mcpTools = append(sess.mcpTools, lateTool)
	sess.rebuildToolDefsCache()
	sess.mu.Unlock()
	prepared, err := sess.prepareModelRequestWithError(tripwireCtx(t), 2, new(events.RoundTimings))
	lateReq := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError after late MCP: %v", err)
	} else if toolNameSetFromDefinitions(lateReq.Tools)["mcp_late__ping"] {
		t.Fatal("code_mode_only must not expose late MCP tool directly on req.Tools")
	}
	if _, ok := sess.codeMode.BuildCatalog().Resolve("mcp_late__ping"); !ok {
		t.Fatal("late MCP tool missing from buildCodeCatalog in code_mode_only")
	}

	// 6. System prompt consistency: UnavailableProfileToolNames omits tools.*-callable tools,
	//    OpenAI wire-mapped canonical HasTool works, and Manager/Memory/CanDelegate stay intact.
	sess.mu.Lock()
	pdata, _ := sess.buildPromptData(sess.env)
	sess.mu.Unlock()
	for _, viaCode := range []string{"exec_command", "read_file", "write_file", "apply_patch", "grep_files", "find_files"} {
		if slices.Contains(pdata.UnavailableProfileToolNames, viaCode) {
			t.Errorf("UnavailableProfileToolNames must omit tools.*-callable %q; got %v", viaCode, pdata.UnavailableProfileToolNames)
		}
	}
	for _, canonical := range []string{"shell", "grep", "glob", "read_file", "apply_patch", "delegate", "run_code"} {
		if !pdata.HasTool(canonical) {
			t.Errorf("promptData.HasTool(%q) = false in code_mode_only, want true", canonical)
		}
	}
	if !pdata.ManagerEnabled || !pdata.ManagerDiscovery || !pdata.ManagerStatus {
		t.Errorf("Manager prompt flags broken in code_mode_only: enabled=%v discovery=%v status=%v", pdata.ManagerEnabled, pdata.ManagerDiscovery, pdata.ManagerStatus)
	}
	if !pdata.MemorySaves || !pdata.CanDelegate {
		t.Errorf("Capability flags broken in code_mode_only: MemorySaves=%v CanDelegate=%v", pdata.MemorySaves, pdata.CanDelegate)
	}
}

func TestToolMode_ExplorerInheritingCodeModeOnlyUsesHybrid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)

	var mu sync.Mutex
	reqsByModel := map[string]llm.Request{}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		mu.Lock()
		reqsByModel[req.Model] = req
		mu.Unlock()
		return agenttest.FinalResponse("child-ok")
	}))

	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		CodeMode:         true,
		ToolMode:         ToolModeCodeModeOnly,
		codeWorkerPool:   newTestCodeWorkerPoolStub(t, nil),
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession root: %v", err)
	}
	defer root.Close()

	// 1. Explorer includes run_code -> downgrades from parent's CodeModeOnly to
	//    Hybrid so focused scouts keep direct tools upfront alongside upfront
	//    run_code and launch-preloaded using-code-mode.
	expArgs, err := decodeDelegateArgs(map[string]any{
		"agent_type": "explorer",
		"prompt":     "inspect files directly",
	})
	if err != nil {
		t.Fatalf("decodeDelegateArgs explorer: %v", err)
	}
	expRes := root.createDelegate(tripwireCtx(t), expArgs)
	if expRes.Err != nil {
		t.Fatalf("createDelegate explorer: %v", expRes.Err)
	}
	expChild := root.subagents.get(expRes.ChildSessionID)
	if expChild == nil || expChild.sess == nil {
		t.Fatalf("missing explorer child session %q", expRes.ChildSessionID)
	}
	if expChild.sess.cfg.ToolMode != ToolModeHybrid || !expChild.sess.cfg.CodeMode {
		t.Fatalf("explorer child config = (ToolMode=%q, CodeMode=%v), want (hybrid, true)", expChild.sess.cfg.ToolMode, expChild.sess.cfg.CodeMode)
	}
	expWire := toolNameSetFromDefinitions(expChild.sess.ToolDefinitions())
	for _, want := range []string{"read_file", "grep_files", "find_files", "run_code", "communicate"} {
		if !expWire[want] {
			t.Errorf("explorer child missing tool %q; got %v", want, toolNamesFromDefinitions(expChild.sess.ToolDefinitions()))
		}
	}
	if expChild.sess.isDeferredTool("run_code") {
		t.Fatal("explorer child in Hybrid mode should preload run_code upfront")
	}

	// 2. Role whose tool allowlist omits run_code (doctor) -> falls back to direct.
	narrowArgs, err := decodeDelegateArgs(map[string]any{
		"agent_type": "doctor",
		"prompt":     "audit session",
	})
	if err != nil {
		t.Fatalf("decodeDelegateArgs narrowed: %v", err)
	}
	narrowRes := root.createDelegate(tripwireCtx(t), narrowArgs)
	if narrowRes.Err != nil {
		t.Fatalf("createDelegate narrowed: %v", narrowRes.Err)
	}
	narrowChild := root.subagents.get(narrowRes.ChildSessionID)
	if narrowChild == nil || narrowChild.sess == nil {
		t.Fatalf("missing narrowed child session %q", narrowRes.ChildSessionID)
	}
	if narrowChild.sess.cfg.ToolMode != ToolModeDirect || narrowChild.sess.cfg.CodeMode {
		t.Fatalf("narrowed child config = (ToolMode=%q, CodeMode=%v), want (direct, false)", narrowChild.sess.cfg.ToolMode, narrowChild.sess.cfg.CodeMode)
	}
	if !toolNameSetFromDefinitions(narrowChild.sess.ToolDefinitions())["read_file"] {
		t.Fatalf("narrowed child stranded without direct read_file: %v", toolNamesFromDefinitions(narrowChild.sess.ToolDefinitions()))
	}

	// 3. subagent includes run_code -> retains parent's code_mode_only.
	subArgs, err := decodeDelegateArgs(map[string]any{
		"agent_type": "subagent",
		"prompt":     "implement with code",
	})
	if err != nil {
		t.Fatalf("decodeDelegateArgs subagent: %v", err)
	}
	subRes := root.createDelegate(tripwireCtx(t), subArgs)
	if subRes.Err != nil {
		t.Fatalf("createDelegate subagent: %v", subRes.Err)
	}
	subChild := root.subagents.get(subRes.ChildSessionID)
	if subChild == nil || subChild.sess == nil {
		t.Fatalf("missing subagent child session %q", subRes.ChildSessionID)
	}
	if subChild.sess.cfg.ToolMode != ToolModeCodeModeOnly || !subChild.sess.cfg.CodeMode {
		t.Fatalf("subagent child config = (ToolMode=%q, CodeMode=%v), want (code_mode_only, true)", subChild.sess.cfg.ToolMode, subChild.sess.cfg.CodeMode)
	}
	if !toolNameSetFromDefinitions(subChild.sess.ToolDefinitions())["run_code"] {
		t.Fatalf("subagent child missing run_code: %v", toolNamesFromDefinitions(subChild.sess.ToolDefinitions()))
	}
	_ = reqsByModel
}

func TestCompactionAndRestore_RecoversWorkspaceGenIDFromRawTranscript(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	}))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		StateDir:       stateDir,
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		ForceRealIO:    true,
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Stage and commit g1 with a blob and L2 manifest via appendToolResults.
	sess.appendTurn(schema.TurnUserInput, llm.User("compute metrics"))
	sess.appendTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: "call-g1", Name: "run_code", Type: "function", Arguments: json.RawMessage(`{"code":"x=1"}`)},
		}},
	})
	blobHash, _, err := sess.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("persisted-blob-g1")), codemode.MaxBlobBytes)
	if err != nil {
		t.Fatalf("PutBlobStream: %v", err)
	}
	g1, err := sess.codeMode.WorkspaceStore().StageGeneration([]byte(`{"x":1}`), []string{blobHash})
	if err != nil {
		t.Fatalf("StageGeneration g1: %v", err)
	}
	const manifestSentinel = "items:array(3), x:number"
	if err := sess.appendToolResults(
		tripwireCtx(t),
		[]llm.ToolCallData{{ID: "call-g1", Name: "run_code", Type: "function"}},
		[]tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-g1",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:       "call-g1",
				WorkspaceGenID:    g1,
				WorkspaceManifest: manifestSentinel,
				Status:            "ok",
			},
		}},
		[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-g1", Name: "run_code", Content: "ok"}}},
	); err != nil {
		t.Fatalf("appendToolResults: %v", err)
	}
	sess.appendTurn(schema.TurnAssistant, llm.Assistant("done 1"))

	// Add enough turns so Layer 3 compaction folds the g1 turn behind a TurnCheckpoint.
	for i := range 6 {
		sess.appendTurn(schema.TurnUserInput, llm.User("follow-up "+string(rune('a'+i))))
		sess.appendTurn(schema.TurnAssistant, llm.Assistant("reply "+string(rune('a'+i))))
	}
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// Verify Layer 3 checkpoint metadata contains g1 and the L2 manifest sentinel.
	var foundCheckpoint bool
	sess.mu.Lock()
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnCheckpoint || turn.Kind == schema.TurnSummary {
			if strings.Contains(turn.Message.Text(), g1) && strings.Contains(turn.Message.Text(), manifestSentinel) {
				foundCheckpoint = true
			}
		}
	}
	sess.mu.Unlock()
	// Check raw transcript entries for the TurnCheckpoint specifically (since Compact may also run L4 summary).
	if !foundCheckpoint {
		data, err := transcriptview.ReadTranscriptFull(tripwireCtx(t), transcriptPath(stateDir, sess.id), stateDir)
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		for _, entry := range data.Entries {
			if entry.Turn.Kind == schema.TurnCheckpoint {
				txt := entry.Turn.Message.Text()
				if strings.Contains(txt, g1) && strings.Contains(txt, manifestSentinel) {
					foundCheckpoint = true
					break
				}
			}
		}
	}
	if !foundCheckpoint {
		t.Fatalf("Layer 3 compaction checkpoint missing workspace_gen_id %q and manifest %q", g1, manifestSentinel)
	}

	// Simulate an uncommitted staged generation g2 + an interrupted tool call with a synthetic repair turn,
	// AND delete head.json to simulate a crash before head promotion (retained-unsynced crash).
	g2, err := sess.codeMode.WorkspaceStore().StageGeneration([]byte(`{"x":999}`), nil)
	if err != nil {
		t.Fatalf("StageGeneration g2: %v", err)
	}
	_ = g2
	sess.appendTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: "call-interrupted", Name: "run_code", Type: "function", Arguments: json.RawMessage(`{"code":"x=999"}`)},
		}},
	})
	repairTurn := conversation.SyntheticToolResultsTurn([]llm.ToolCallData{{ID: "call-interrupted", Name: "run_code"}})
	sess.recordTurn(repairTurn, repairTurn)

	sessID := sess.ID()
	sess.Close()

	headPath := filepath.Join(schema.SessionWorkDir(stateDir, sessID), "code_workspace", "head.json")
	if err := os.Remove(headPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove head.json: %v", err)
	}

	meta, err := schema.LoadSessionMeta(stateDir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workDir), meta, RestoreSessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	gotGen, gotSnap, err := restored.codeMode.WorkspaceStore().LoadHead()
	if err != nil {
		t.Fatalf("restored LoadHead: %v", err)
	}
	if gotGen != g1 || string(gotSnap) != `{"x":1}` {
		t.Fatalf("restored workspace head = (%q, %q), want (%q, {\"x\":1})", gotGen, gotSnap, g1)
	}
	gotBlob, err := restored.codeMode.WorkspaceStore().ReadBlob(blobHash)
	if err != nil || string(gotBlob) != "persisted-blob-g1" {
		t.Fatalf("restored blob = (%q, %v), want persisted-blob-g1", gotBlob, err)
	}
}

func TestAutoDisclosure_UsingCodeModeTriggersOnLargeArtifactAnd15MCPTools(t *testing.T) {
	t.Parallel()

	t.Run("hybrid_preloads_at_launch_and_does_not_duplicate_on_large_artifact_or_15_mcp", func(t *testing.T) {
		t.Parallel()
		store, err := artifactstore.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		sess := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			ToolMode:       ToolModeHybrid,
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			artifactStore:  store,
		}))

		sess.mu.Lock()
		for i := range 15 {
			sess.mcpTools = append(sess.mcpTools, llm.ToolDefinition{Name: "mcp__t" + string(rune('a'+i))})
		}
		sess.mu.Unlock()

		// Large artifact still auto-discloses reading-transcripts without auto-injecting using-code-mode.
		bigFull := strings.Repeat("b", 120*1024)
		bigRef, err := store.Put([]byte(bigFull))
		if err != nil {
			t.Fatal(err)
		}
		bigRes := tool.ExecResult{
			ToolName:          "read_file",
			CallID:            "c-big",
			Output:            "preview\nRead with: read_transcript(transcript_ref=\"" + bigRef + "\")",
			FullOutput:        bigFull,
			RecoverableOutput: bigFull,
			Truncated:         true,
		}
		if err := sess.maybeDiscloseGuidesForToolRound(tripwireCtx(t), []llm.ToolCallData{{ID: "c-big", Name: "read_file"}}, []tool.ExecResult{bigRes}); err != nil {
			t.Fatalf("maybeDiscloseGuidesForToolRound(big): %v", err)
		}
		hasObligation := func(name string) bool {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			return slices.ContainsFunc(sess.skills.Lifecycle().Obligations, func(o schema.SkillDeliveryObligation) bool {
				return o.Identity.Name == name && o.Route == "auto_disclosure"
			})
		}
		if hasObligation("using-code-mode") {
			t.Fatal("hybrid session unexpectedly auto-disclosed using-code-mode onto Turn 2")
		}
		if !hasObligation(skill.ReadingTranscriptsSkillName) {
			t.Fatal(">100 KiB artifact must still disclose reading-transcripts")
		}
	})
}

// The code_mode_only direct surface is served only by a code_mode_only session
// that registered run_code; other modes never serve it even with run_code
// registered, and a code_mode_only session without run_code falls back.
func TestIsCodeModeOnlySurfaceDependsOnModeAndRunCodeRegistration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode string
		codeMode   bool
		want       bool
	}{
		{name: "hybrid", mode: ToolModeHybrid, codeMode: true},
		{name: "direct", mode: ToolModeDirect, codeMode: true},
		{name: "code_mode_only_without_run_code", mode: ToolModeCodeModeOnly},
		{name: "code_mode_only_with_run_code", mode: ToolModeCodeModeOnly, codeMode: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t, withConfig(SessionConfig{
				ToolMode:       tc.mode,
				CodeMode:       tc.codeMode,
				codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			}))
			sess.mu.Lock()
			got := sess.isCodeModeOnlySurfaceLocked()
			sess.mu.Unlock()
			if got != tc.want {
				t.Fatalf("isCodeModeOnlySurfaceLocked() = %v in %s, want %v", got, tc.mode, tc.want)
			}
		})
	}
}

func TestToolMode_CodeModeOnlyOverridesGooglePinnedNativeSearchOnWire(t *testing.T) {
	t.Parallel()

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"int_1","status":"completed","outputs":[{"type":"text","text":"ok"}],"usage":{"total_input_tokens":5,"total_output_tokens":2}}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	prof := newGeminiProfile("gemini-3.8-flash")
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withProfile(prof), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		testOnly:       testConfig{skipGitSnapshot: true},
	}))

	toolDefs := sess.ToolDefinitions()
	req := sess.buildModelRequest(prof, "system", []llm.Message{llm.User("inspect workspace")}, toolDefs, "", llm.ToolsJSONBytes(toolDefs))
	if req.WebSearch {
		t.Fatal("code_mode_only request must have WebSearch=false")
	}

	res := registry.Resolved{
		Instance: "google",
		Protocol: registry.ProtocolGoogle,
		WireID:   "gemini-3.8-flash",
		Caps: registry.Caps{
			Tools:     new(true),
			WebSearch: new(true),
		},
		Transport: registry.Transport{
			BaseURL:    srv.URL,
			Endpoint:   "/v1beta/interactions",
			Auth:       registry.AuthHeader,
			AuthHeader: "x-goog-api-key",
			Body: map[string]any{
				"tools":                         []map[string]any{{"type": "google_search"}},
				"generation_config.temperature": 0.25,
			},
		},
		Credential: registry.Credential{Value: "test-key", Source: "api_key"},
	}

	if _, err := (&google.Protocol{Client: srv.Client()}).Complete(tripwireCtx(t), req, res); err != nil {
		t.Fatalf("google Complete: %v", err)
	}

	rawTools, ok := capturedBody["tools"].([]any)
	if !ok || len(rawTools) == 0 {
		t.Fatalf("wire body tools = %#v, want run_code and direct control tools", capturedBody["tools"])
	}
	seenFuncs := map[string]bool{}
	for _, entry := range rawTools {
		m, _ := entry.(map[string]any)
		if m["type"] == "google_search" {
			t.Fatalf("code_mode_only wire body unexpectedly sent pinned google_search: %#v", rawTools)
		}
		if name, _ := m["name"].(string); name != "" {
			seenFuncs[name] = true
		}
	}
	if !seenFuncs["run_code"] || !seenFuncs["communicate"] {
		t.Fatalf("code_mode_only wire functions = %v, want run_code and communicate", seenFuncs)
	}
	genCfg, _ := capturedBody["generation_config"].(map[string]any)
	if genCfg["temperature"] != 0.25 {
		t.Fatalf("other Transport.Body config was not preserved: generation_config=%#v", genCfg)
	}
}
