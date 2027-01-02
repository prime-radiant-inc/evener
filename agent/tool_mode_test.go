package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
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
	sess.mcp.SetToolDefinitions(append(sess.mcp.ToolDefinitions(), lateTool))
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
			sess.mcp.SetToolDefinitions(append(sess.mcp.ToolDefinitions(), llm.ToolDefinition{Name: "mcp__t" + string(rune('a'+i))}))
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

func TestToolsOnlySessionLifecycleAndToolDispatch(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	stateDir := t.TempDir()

	// Seed a workspace file so read_file and edit_file exercise real execenv + readGuard.
	target := filepath.Join(workDir, "sample.txt")
	if err := os.WriteFile(target, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatalf("write seed file: %v", err)
	}
	// Seed a tiny valid 1x1 PNG to verify ImageData round-trips out of read_file
	// without needing an Evener vision provider.
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	imgPath := filepath.Join(workDir, "pixel.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatalf("write seed png: %v", err)
	}

	var metaUpdates int
	var savedHumanNote = "PRESERVED_HUMAN_NOTE"
	var savedAgentNote string
	nameMap := map[string]string{
		"read_file": "mcp__evener__read_file",
		"edit_file": "mcp__evener__edit_file",
		"shell":     "mcp__evener__shell",
	}
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{
		HarnessID:        "test-harness",
		ToolNameMap:      nameMap,
		ToolResultImages: true,
	})
	sess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:               true,
		StateDir:                stateDir,
		UserInstructionOverride: "SENTINEL_TOOLS_ONLY_PROMPT_42",
		ExternalUpdateMeta: func(update func(*schema.SessionMeta)) error {
			metaUpdates++
			m := schema.SessionMeta{HumanNote: savedHumanNote}
			update(&m)
			savedHumanNote = m.HumanNote
			savedAgentNote = m.AgentNote
			return nil
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly): %v", err)
	}
	defer sess.Close()
	if metaUpdates != 0 {
		t.Fatalf("NewSession(ToolsOnly) must not auto-save meta on init, got %d calls", metaUpdates)
	}

	// ProcessInput is refused with ErrToolsOnlySession.
	if _, err := sess.ProcessInput(t.Context(), "hi", nil); !errors.Is(err, ErrToolsOnlySession) {
		t.Fatalf("ProcessInput err = %v, want ErrToolsOnlySession", err)
	}

	// No competing transcript.jsonl or meta.json is written by a ToolsOnly session.
	if _, err := os.Stat(schema.SessionTranscriptPath(stateDir, sess.ID())); !os.IsNotExist(err) {
		t.Fatalf("expected no transcript.jsonl for ToolsOnly session, stat err = %v", err)
	}
	if _, err := os.Stat(schema.SessionMetaPath(stateDir, sess.ID())); !os.IsNotExist(err) {
		t.Fatalf("expected no direct meta.json overwrite for ToolsOnly session, stat err = %v", err)
	}

	// Tool registry omits communicate and compact_context (when ExternalCompaction is nil),
	// and retains core Evener tools.
	defs := sess.ExternalToolDefinitions()
	defNames := make([]string, 0, len(defs))
	for _, d := range defs {
		defNames = append(defNames, d.Name)
	}
	for _, want := range []string{"read_file", "edit_file", "write_file", "shell", "task_list", "notes_agent_set", "ask_user"} {
		if !slices.Contains(defNames, want) {
			t.Fatalf("ExternalToolDefinitions missing %q (got %v)", want, defNames)
		}
	}
	for _, forbidden := range []string{"communicate", "compact_context", "delegate", "delegate_send", "manage_worktree"} {
		if slices.Contains(defNames, forbidden) {
			t.Fatalf("ExternalToolDefinitions must omit %q in ToolsOnly mode", forbidden)
		}
	}
	// Job tool descriptions must never contain empty-backtick placeholders when resultToolName is empty.
	for _, d := range defs {
		if strings.Contains(d.Description, "``") {
			t.Fatalf("tool %q description contains empty-backtick placeholder: %q", d.Name, d.Description)
		}
	}

	// Frozen system prompt carries caller sentinel and has no ResultToolName.
	prompt := sess.SystemPrompt()
	if !strings.Contains(prompt, "SENTINEL_TOOLS_ONLY_PROMPT_42") {
		t.Fatalf("SystemPrompt missing caller sentinel")
	}

	// Dispatch via wire-mapped name (mcp__evener__read_file) and canonical name.
	readRes, err := sess.InvokeExternalTool(t.Context(), "call-read-1", "mcp__evener__read_file", json.RawMessage(`{"file_path":"sample.txt"}`))
	if err != nil {
		t.Fatalf("InvokeExternalTool(read_file): %v", err)
	}
	if readRes.IsError || readRes.ToolName != "read_file" || !strings.Contains(readRes.Output, "beta") {
		t.Fatalf("unexpected read_file result: %+v", readRes)
	}

	// Image read returns raw ImageData + image/png without a vision provider.
	imgRes, err := sess.InvokeExternalTool(t.Context(), "call-img-1", "read_file", json.RawMessage(`{"file_path":"pixel.png"}`))
	if err != nil {
		t.Fatalf("InvokeExternalTool(read_file image): %v", err)
	}
	if imgRes.IsError || len(imgRes.ImageData) == 0 || imgRes.ImageMediaType != "image/png" {
		t.Fatalf("expected image bytes and image/png, got isError=%v len=%d mime=%q out=%q", imgRes.IsError, len(imgRes.ImageData), imgRes.ImageMediaType, imgRes.Output)
	}

	// edit_file mutates the real file on disk.
	editRes, err := sess.InvokeExternalTool(t.Context(), "call-edit-1", "mcp__evener__edit_file", json.RawMessage(`{"file_path":"sample.txt","old_string":"beta","new_string":"gamma"}`))
	if err != nil || editRes.IsError {
		t.Fatalf("InvokeExternalTool(edit_file): res=%+v err=%v", editRes, err)
	}
	updated, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read updated file: %v", err)
	}
	if string(updated) != "alpha\ngamma\n" {
		t.Fatalf("updated file = %q, want %q", string(updated), "alpha\ngamma\n")
	}

	// notes_agent_set persists through ExternalUpdateMeta without clobbering HumanNote.
	noteRes, err := sess.InvokeExternalTool(t.Context(), "call-note-1", "notes_agent_set", json.RawMessage(`{"content":"SENTINEL_NOTE_99"}`))
	if err != nil || noteRes.IsError {
		t.Fatalf("InvokeExternalTool(notes_agent_set): res=%+v err=%v", noteRes, err)
	}
	if metaUpdates == 0 || savedAgentNote != "SENTINEL_NOTE_99" || savedHumanNote != "PRESERVED_HUMAN_NOTE" {
		t.Fatalf("ExternalUpdateMeta calls=%d agent=%q human=%q, want >=1, SENTINEL_NOTE_99, PRESERVED_HUMAN_NOTE", metaUpdates, savedAgentNote, savedHumanNote)
	}

	// dispatchedToolArgs must not retain payloads across external calls.
	sess.mu.Lock()
	retainedArgs := len(sess.dispatchedToolArgs)
	sess.mu.Unlock()
	if retainedArgs != 0 {
		t.Fatalf("dispatchedToolArgs retained %d entries after InvokeExternalTool, want 0", retainedArgs)
	}

	// Background shell AND task_list daemon steering both trigger SetNotifyFunc.
	var wakeCount atomic.Int64
	sess.SetNotifyFunc(func() {
		wakeCount.Add(1)
	})
	taskRes, err := sess.InvokeExternalTool(t.Context(), "call-task-1", "task_list", json.RawMessage(`{"add":[{"description":"Check steering wakeup","prompt":"Verify steering wake"}]}`))
	if err != nil || taskRes.IsError {
		t.Fatalf("InvokeExternalTool(task_list add): res=%+v err=%v", taskRes, err)
	}
	taskStartRes, err := sess.InvokeExternalTool(t.Context(), "call-task-2", "task_list", json.RawMessage(`{"update":[{"id":1,"status":"in_progress"}]}`))
	if err != nil || taskStartRes.IsError {
		t.Fatalf("InvokeExternalTool(task_list start): res=%+v err=%v", taskStartRes, err)
	}
	testwait.Until(t, "task_list steering wake notification", func() bool {
		return wakeCount.Load() > 0
	})
	var taskNotifs []ExternalNotification
	sess.DrainExternalNotifications(func(n ExternalNotification) error {
		taskNotifs = append(taskNotifs, n)
		return nil
	})
	if len(taskNotifs) == 0 {
		t.Fatal("expected task_list steering notification to drain")
	}
	beforeShellWakes := wakeCount.Load()
	shRes, err := sess.InvokeExternalTool(t.Context(), "call-sh-1", "mcp__evener__shell", json.RawMessage(`{"command":"printf 'BG_DONE_MARKER'","mode":"background"}`))
	if err != nil || shRes.IsError {
		t.Fatalf("InvokeExternalTool(shell background): res=%+v err=%v", shRes, err)
	}
	// ToolsOnly sessions have no communicate tool; background reminders must not instruct it.
	if strings.Contains(shRes.Output, "communicate") {
		t.Fatalf("ToolsOnly background shell output must not instruct communicate: %q", shRes.Output)
	}
	var notifs []ExternalNotification
	testwait.Until(t, "background shell completion notification", func() bool {
		if wakeCount.Load() <= beforeShellWakes {
			return false
		}
		sess.DrainExternalNotifications(func(n ExternalNotification) error {
			notifs = append(notifs, n)
			return nil
		})
		return len(notifs) > 0
	})
	if len(notifs) == 0 || notifs[0].Kind != events.SteeringKindNotification || !strings.Contains(notifs[0].Text, "BG_DONE_MARKER") {
		t.Fatalf("expected %q carrying BG_DONE_MARKER, got %+v", events.SteeringKindNotification, notifs)
	}
	// Draining must settle durable job notification delivery on disk.
	if rec, err := sess.jobManager.loadStoredJob(notifs[0].JobID); err != nil {
		t.Fatalf("load job store: %v", err)
	} else if rec == nil || jobstore.ShouldDeliver(rec) {
		t.Fatalf("expected delivered job notification to settle delivery state, rec=%+v", rec)
	}

	// Delivery failure must requeue steering without losing it.
	if err := sess.steerKind("RETRY_STEER_MARKER", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("steerKind: %v", err)
	}
	sess.DrainExternalNotifications(func(ExternalNotification) error {
		return errors.New("transient failure")
	})
	var retried []ExternalNotification
	sess.DrainExternalNotifications(func(n ExternalNotification) error {
		retried = append(retried, n)
		return nil
	})
	if len(retried) != 1 || retried[0].Text != "RETRY_STEER_MARKER" {
		t.Fatalf("expected failed steering to requeue, got %+v", retried)
	}
}

func TestToolsOnlyChildEnforcesSubagentIsolation(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "antigravity"})
	sess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:        true,
		ToolsOnlyChild:   true,
		DisableSubagents: true,
		NonInteractive:   true,
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "proj-1",
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnlyChild): %v", err)
	}
	defer sess.Close()

	defs := sess.ExternalToolDefinitions()
	defNames := make([]string, 0, len(defs))
	for _, d := range defs {
		defNames = append(defNames, d.Name)
	}
	for _, forbidden := range []string{"memory_write", "memory_edit", "memory_delete", "urls_add", "urls_remove", "manage_worktree", "job_watch", "ask_user", "delegate", "delegate_send", "communicate"} {
		if slices.Contains(defNames, forbidden) {
			t.Fatalf("ToolsOnlyChild must omit %q (got %v)", forbidden, defNames)
		}
	}
	if !slices.Contains(defNames, "read_file") || !slices.Contains(defNames, "memory_read") {
		t.Fatalf("ToolsOnlyChild should retain read_file and memory_read (got %v)", defNames)
	}

	// Background shell reminders on ToolsOnlyChild must not promise the root's
	// automatic wake loop or instruct communicate/job_watch.
	rootSess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:        true,
		DisableSubagents: true,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly root): %v", err)
	}
	defer rootSess.Close()
	childPrompt, _ := sess.buildPromptData(sess.currentEnv())
	rootPrompt, _ := rootSess.buildPromptData(rootSess.currentEnv())
	if !childPrompt.ToolsOnlyChild || !childPrompt.HasTool("shell") || rootPrompt.ToolsOnlyChild {
		t.Fatal("expected only the delegated shell host to receive the child prompt budget")
	}
	childShell, err := sess.InvokeExternalTool(t.Context(), "child-bg-1", "shell", json.RawMessage(`{"command":"printf 'CHILD_BG'","mode":"background"}`))
	if err != nil || childShell.IsError {
		t.Fatalf("child background shell: res=%+v err=%v", childShell, err)
	}
	rootShell, err := rootSess.InvokeExternalTool(t.Context(), "root-bg-1", "shell", json.RawMessage(`{"command":"printf 'ROOT_BG'","mode":"background"}`))
	if err != nil || rootShell.IsError {
		t.Fatalf("root background shell: res=%+v err=%v", rootShell, err)
	}
	stripJobID := func(out string) string {
		start := strings.Index(out, "<system-reminder>")
		end := strings.Index(out, "</system-reminder>")
		if start < 0 || end < start {
			return ""
		}
		rem := out[start:end]
		if idx := strings.Index(rem, "log job:"); idx >= 0 {
			if closeIdx := strings.Index(rem[idx:], ")"); closeIdx >= 0 {
				rem = rem[:idx] + "log job:<id>" + rem[idx+closeIdx:]
			}
		}
		return rem
	}
	childRem := stripJobID(childShell.Output)
	rootRem := stripJobID(rootShell.Output)
	if childRem == "" || rootRem == "" {
		t.Fatalf("expected <system-reminder> on both child (%q) and root (%q)", childShell.Output, rootShell.Output)
	}
	if childRem == rootRem {
		t.Fatalf("ToolsOnlyChild background shell reminder must differ from ToolsOnly root wake-loop reminder: both=%q", childRem)
	}
	if strings.Contains(childRem, "communicate") || strings.Contains(childRem, "job_watch") {
		t.Fatalf("ToolsOnlyChild reminder must not instruct unavailable tools: %q", childRem)
	}
}

func TestInvokeExternalToolRefusesNativeSession(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if _, err := sess.InvokeExternalTool(t.Context(), "call-native-1", "read_file", json.RawMessage(`{"file_path":"sample.txt"}`)); !errors.Is(err, ErrNotToolsOnlySession) {
		t.Fatalf("InvokeExternalTool on native session err = %v, want ErrNotToolsOnlySession", err)
	}
}

func TestToolsOnlyExternalCompactionAndSkillReload(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	skillsDir := filepath.Join(workDir, "skills")
	skillDir := filepath.Join(skillsDir, "deploy-helper")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	skillBody := "---\nname: deploy-helper\ndescription: Deployment checklist\n---\n\nSENTINEL_SKILL_BODY_9001\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBody), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	var gotReqs []ExternalCompactionRequest
	var persistedSkills *schema.SkillLifecycleSnapshot
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "claude"})
	root, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:  true,
		StateDir:   t.TempDir(),
		SkillsDirs: []string{skillsDir},
		ExternalUpdateMeta: func(update func(*schema.SessionMeta)) error {
			m := schema.SessionMeta{}
			update(&m)
			if m.Skills != nil {
				cloned := m.Skills.Clone()
				persistedSkills = &cloned
			}
			return nil
		},
		ExternalCompaction: func(_ context.Context, req ExternalCompactionRequest) (string, error) {
			gotReqs = append(gotReqs, req)
			return "EXTERNAL_COMPACT_ACK", nil
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly root): %v", err)
	}
	defer root.Close()

	// Root with ExternalCompaction registers compact_context.
	var rootHasCompact bool
	for _, d := range root.ExternalToolDefinitions() {
		if d.Name == "compact_context" {
			rootHasCompact = true
		}
	}
	if !rootHasCompact {
		t.Fatal("expected compact_context to be registered when ExternalCompaction is set on root")
	}

	// Activate skill via use_skill so it enters the session's skill inventory.
	useRes, err := root.InvokeExternalTool(t.Context(), "call-skill-1", "use_skill", json.RawMessage(`{"skill_name":"deploy-helper"}`))
	if err != nil || useRes.IsError {
		t.Fatalf("use_skill: res=%+v err=%v", useRes, err)
	}

	// Clear-only call routes with ClearOnly=true and ReloadSkillsState="absent".
	clearRes, err := root.InvokeExternalTool(t.Context(), "call-compact-clear", "compact_context", json.RawMessage(`{"note_to_self":""}`))
	if err != nil || clearRes.IsError {
		t.Fatalf("compact_context clear: res=%+v err=%v", clearRes, err)
	}
	if len(gotReqs) != 1 || !gotReqs[0].ClearOnly || gotReqs[0].ReloadSkillsState != "absent" {
		t.Fatalf("unexpected clear compaction request: %+v", gotReqs)
	}

	// Full request forwards note, instructions, and validated reload_skills list.
	reqRes, err := root.InvokeExternalTool(t.Context(), "call-compact-1", "compact_context", json.RawMessage(`{"note_to_self":"SENTINEL_NOTE_55","compaction_instructions":"KEEP_DECISIONS_77","reload_skills":["deploy-helper"]}`))
	if err != nil || reqRes.IsError || reqRes.Output != "EXTERNAL_COMPACT_ACK" {
		t.Fatalf("compact_context request: res=%+v err=%v", reqRes, err)
	}
	if len(gotReqs) != 2 {
		t.Fatalf("expected 2 ExternalCompaction calls, got %d", len(gotReqs))
	}
	r := gotReqs[1]
	if r.ClearOnly || r.NoteToSelf != "SENTINEL_NOTE_55" || r.CompactionInstructions != "KEEP_DECISIONS_77" || r.ReloadSkillsState != "valid" || !slices.Equal(r.ReloadSkills, []string{"deploy-helper"}) {
		t.Fatalf("unexpected compaction request: %+v", r)
	}

	// RenderExternalPostCompactionHandoff includes verbatim note and reloaded skill body.
	handoff := root.RenderExternalPostCompactionHandoff(t.Context(), r.NoteToSelf, r.ReloadSkills, r.ReloadSkillsState, r.ReloadSkillsError)
	if !strings.Contains(handoff, "SENTINEL_NOTE_55") || !strings.Contains(handoff, "SENTINEL_SKILL_BODY_9001") {
		t.Fatalf("handoff missing note or skill body: %q", handoff)
	}

	// Skill inventory must persist to SessionMeta.Skills and restore cleanly via SyncExternalSkills.
	if persistedSkills == nil || persistedSkills.Inventory["deploy-helper"].Ordinary == nil {
		t.Fatalf("expected use_skill in ToolsOnly mode to persist skill inventory, got %+v", persistedSkills)
	}
	resumed, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:  true,
		SkillsDirs: []string{skillsDir},
		ExternalCompaction: func(_ context.Context, req ExternalCompactionRequest) (string, error) {
			gotReqs = append(gotReqs, req)
			return "RESUMED_ACK", nil
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly resumed): %v", err)
	}
	defer resumed.Close()
	resumed.SyncExternalSkills(persistedSkills)
	resumedReq, err := resumed.InvokeExternalTool(t.Context(), "call-compact-resumed", "compact_context", json.RawMessage(`{"note_to_self":"RESUMED_NOTE","reload_skills":["deploy-helper"]}`))
	if err != nil || resumedReq.IsError {
		t.Fatalf("resumed compact_context: res=%+v err=%v", resumedReq, err)
	}
	if last := gotReqs[len(gotReqs)-1]; last.ReloadSkillsState != "valid" || !slices.Equal(last.ReloadSkills, []string{"deploy-helper"}) {
		t.Fatalf("resumed compact_context reload selection = %+v, want valid [deploy-helper]", last)
	}

	// Delegated ToolsOnlyChild never registers compact_context even if callback is passed.
	child, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:      true,
		ToolsOnlyChild: true,
		ExternalCompaction: func(_ context.Context, _ ExternalCompactionRequest) (string, error) {
			return "", nil
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnlyChild): %v", err)
	}
	defer child.Close()
	for _, d := range child.ExternalToolDefinitions() {
		if d.Name == "compact_context" {
			t.Fatal("ToolsOnlyChild must never register compact_context")
		}
	}
}

func TestToolsOnlyRetirementWaitsForFirstPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		stop         bool
	}{
		{"context", `{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"first"}}`, false},
		{"stop", `{"continue":false,"stopReason":"blocked"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command, err := json.Marshal("printf '%s' '" + tc.output + "'")
			if err != nil {
				t.Fatal(err)
			}
			dir := writePluginHooks(t, "startup", `{"hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":`+string(command)+`}]}]}}`)
			prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "claude"})
			s, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
				ToolsOnly: true, StateDir: t.TempDir(), PluginDirs: []string{dir}, SessionStartKind: plugin.SessionStartKindStartup,
				testOnly: testConfig{skipGitSnapshot: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c, err := NewRetirementController(0, RealRetirementClock())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachExternalRoot(s, func() []RetirementBlocker { return nil }); err != nil {
				t.Fatal(err)
			}
			if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
				t.Fatalf("claim before first prompt: %v, %v", claim, err)
			}
			contexts, stop := s.TakeExternalStartupContext()
			if (stop != "") != tc.stop || (len(contexts) != 0) == tc.stop {
				t.Fatalf("context=%v, stop=%q", contexts, stop)
			}
			if claim, blockers, err := c.TryClaim(true); err != nil || claim == nil {
				t.Fatalf("blockers after consumption: %v, %v", blockers, err)
			}
		})
	}
}

func TestToolsOnlyPluginHooksSkillsAndDeferredSessionStart(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	stateDir := t.TempDir()
	pluginDir := makePluginDir(t, "acp-parity-plugin")

	// Add a plugin skill so we verify plugin skills load into the prompt and use_skill.
	skillDir := filepath.Join(pluginDir, "skills", "deploy-check")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: deploy-check\ndescription: Plugin deploy check\n---\nPLUGIN_SKILL_BODY_7711\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Add SessionStart hooks for startup and resume emitting ModelContext.
	hooksDir := filepath.Join(pluginDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"hooks": {
			"SessionStart": [
				{
					"matcher": "startup",
					"hooks": [{"type": "command", "command": "printf '{\"hookSpecificOutput\":{\"hookEventName\":\"SessionStart\",\"additionalContext\":\"STARTUP_HOOK_CTX_901\"}}'"}]
				},
				{
					"matcher": "resume",
					"hooks": [{"type": "command", "command": "printf '{\"hookSpecificOutput\":{\"hookEventName\":\"SessionStart\",\"additionalContext\":\"RESUME_HOOK_CTX_902\"}}'"}]
				}
			]
		}
	}`
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "claude"})
	fresh, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:        true,
		StateDir:         stateDir,
		PluginDirs:       []string{pluginDir},
		SessionStartKind: plugin.SessionStartKindStartup,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly fresh with plugin): %v", err)
	}
	defer fresh.Close()

	// SessionStart ModelContext must NOT enter the steering queue (which would
	// wake an idle ACP thread before the user sends a prompt).
	var drained []ExternalNotification
	fresh.DrainExternalNotifications(func(n ExternalNotification) error {
		drained = append(drained, n)
		return nil
	})
	if len(drained) != 0 {
		t.Fatalf("expected no autonomous steering notifications from SessionStart hook, got %+v", drained)
	}

	contexts, stopReason := fresh.TakeExternalStartupContext()
	if stopReason != "" {
		t.Fatalf("unexpected stopReason: %q", stopReason)
	}
	if len(contexts) != 1 || !strings.Contains(contexts[0], "STARTUP_HOOK_CTX_901") {
		t.Fatalf("TakeExternalStartupContext() = %q, want STARTUP_HOOK_CTX_901", contexts)
	}
	// Second drain is a no-op.
	if again, _ := fresh.TakeExternalStartupContext(); len(again) != 0 {
		t.Fatalf("second TakeExternalStartupContext() = %q, want empty", again)
	}

	// Plugin skill is advertised in the frozen prompt and activatable via use_skill.
	if !strings.Contains(fresh.SystemPrompt(), "acp-parity-plugin:deploy-check") {
		t.Fatalf("SystemPrompt missing plugin skill catalog entry")
	}
	skillRes, err := fresh.InvokeExternalTool(t.Context(), "call-plugin-skill", "use_skill", json.RawMessage(`{"skill_name":"acp-parity-plugin:deploy-check"}`))
	if err != nil || skillRes.IsError || !strings.Contains(skillRes.Output, "PLUGIN_SKILL_BODY_7711") {
		t.Fatalf("use_skill(plugin skill) = %+v err=%v", skillRes, err)
	}

	// Resume defers SessionStart(resume) until PrepareExternalSessionStart is called.
	resumed, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:        true,
		ToolsOnlyResume:  true,
		StateDir:         stateDir,
		PluginDirs:       []string{pluginDir},
		SessionStartKind: plugin.SessionStartKindResume,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly resume with plugin): %v", err)
	}
	defer resumed.Close()
	if before, _ := resumed.TakeExternalStartupContext(); len(before) != 0 {
		t.Fatalf("expected resume SessionStart hook to be deferred before PrepareExternalSessionStart, got %q", before)
	}
	resumed.PrepareExternalSessionStart(t.Context())
	after, _ := resumed.TakeExternalStartupContext()
	if len(after) != 1 || !strings.Contains(after[0], "RESUME_HOOK_CTX_902") {
		t.Fatalf("after PrepareExternalSessionStart = %q, want RESUME_HOOK_CTX_902", after)
	}
}

func TestToolsOnlyAskUserRootOnlyAndPendingSnapshot(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	stateDir := t.TempDir()
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "claude"})

	root, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly: true,
		StateDir:  stateDir,
		testOnly:  testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly root): %v", err)
	}
	defer root.Close()
	root.SetBootGeneration("gen-7")

	askCtx := WithExternalTurnID(t.Context(), "turn-ask-1")
	args := json.RawMessage(`{"questions":[{"header":"Region","question":"Which region should we target?","options":[{"label":"us-east-1","description":"Virginia"},{"label":"eu-west-1","description":"Ireland"}]}]}`)
	res, err := root.InvokeExternalTool(askCtx, "call-ask-1", "ask_user", args)
	if err != nil || res.IsError {
		t.Fatalf("InvokeExternalTool(ask_user): res=%+v err=%v", res, err)
	}
	if len(res.ToolState) == 0 {
		t.Fatalf("expected structured AskUserState in ToolState")
	}
	var askState schema.AskUserState
	if err := json.Unmarshal(res.ToolState, &askState); err != nil {
		t.Fatalf("unmarshal AskUserState: %v", err)
	}
	if len(askState.Questions) != 1 || askState.Questions[0].Question != "Which region should we target?" {
		t.Fatalf("unexpected AskUserState: %+v", askState)
	}

	q, state := root.PendingAskSnapshot()
	if q == nil || q.TurnID != "turn-ask-1" || q.CallID != "call-ask-1" {
		t.Fatalf("PendingAskSnapshot question = %+v, want turn-ask-1/call-ask-1", q)
	}
	if state == nil || state.BootGeneration != "gen-7" || len(state.Calls) != 1 || state.Calls[0].TurnID != "turn-ask-1" {
		t.Fatalf("PendingAskSnapshot state = %+v", state)
	}

	root.ClearExternalPendingAsk()
	if qAfter, stateAfter := root.PendingAskSnapshot(); qAfter != nil || len(stateAfter.Calls) != 0 {
		t.Fatalf("expected ClearExternalPendingAsk to clear pending questions, got q=%+v state=%+v", qAfter, stateAfter)
	}

	// Non-interactive and ToolsOnlyChild omit ask_user.
	for _, tc := range []struct {
		name string
		cfg  SessionConfig
	}{
		{name: "non-interactive", cfg: SessionConfig{ToolsOnly: true, NonInteractive: true, StateDir: stateDir, testOnly: testConfig{skipGitSnapshot: true}}},
		{name: "child", cfg: SessionConfig{ToolsOnly: true, ToolsOnlyChild: true, StateDir: stateDir, testOnly: testConfig{skipGitSnapshot: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), tc.cfg)
			if err != nil {
				t.Fatalf("NewSession(%s): %v", tc.name, err)
			}
			defer s.Close()
			for _, def := range s.ExternalToolDefinitions() {
				if def.Name == "ask_user" {
					t.Fatalf("%s ToolsOnly session must omit ask_user", tc.name)
				}
			}
		})
	}

	// RestoreExternalPendingAskFromTranscript restores unanswered asks even when
	// the ACP harness emitted trailing assistant text after ask_user, and drops
	// asks whose turn settled as interrupted (Stop).
	writeTranscript := func(turns []schema.Turn) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "transcript.jsonl")
		w, err := transcript.NewWriter(p, transcript.Header{SessionID: root.ID(), WorkingDir: workDir})
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		for _, turn := range turns {
			if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorSynced, Place: transcript.PlaceInTurn(turn.TurnID)}); err != nil {
				_ = w.Close()
				t.Fatalf("Record: %v", err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return p
	}
	askStateJSON, err := json.Marshal(schema.AskUserState{
		Version: 1,
		Questions: []schema.AskUserQuestion{{
			Header:   "Region",
			Question: "Which region should we target?",
			Options:  []schema.AskUserOption{{Label: "us-east-1"}, {Label: "eu-west-1"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	askTurnWithTrailingText := []schema.Turn{
		{Format: schema.TurnFormatIdentity, TurnID: "turn-acp-1", Kind: schema.TurnUserInput, Message: llm.User("deploy")},
		{Format: schema.TurnFormatIdentity, TurnID: "turn-acp-1", Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: "acp-call-1", Name: "ask_user", Arguments: args},
			}},
		}},
		{Format: schema.TurnFormatIdentity, TurnID: "turn-acp-1", Kind: schema.TurnToolResults, Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{
				Kind:       llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{ToolCallID: "acp-call-1", Name: "ask_user", Content: askUserAckText, ToolState: askStateJSON},
			}},
		}},
		{Format: schema.TurnFormatIdentity, TurnID: "turn-acp-1", Kind: schema.TurnAssistant, Message: llm.Assistant("Waiting for your choice.")},
		{Format: schema.TurnFormatIdentity, TurnID: "turn-acp-1", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
	}
	archived, _ := transcripttest.SeedIdle(t, t.TempDir(), root.ID(), askTurnWithTrailingText...)
	for _, path := range []string{writeTranscript(askTurnWithTrailingText), archived} {
		restored, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
			ToolsOnly:       true,
			ToolsOnlyResume: true,
			StateDir:        stateDir,
			testOnly:        testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession(restored): %v", err)
		}
		restored.RestoreExternalPendingAskFromTranscript(path)
		q, st := restored.PendingAskSnapshot()
		restored.Close()
		if q == nil || q.CallID != "acp-call-1" || q.TurnID != "turn-acp-1" || len(st.Calls) != 1 {
			t.Fatalf("restored pending ask from %s = q:%+v st:%+v, want acp-call-1/turn-acp-1", path, q, st)
		}
	}

	// Interrupted turn (Stop) must not restore pending ask.
	interruptedTurns := append(slices.Clone(askTurnWithTrailingText[:len(askTurnWithTrailingText)-1]),
		schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn-acp-1", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnInterrupted}},
	)
	restoredStopped, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:       true,
		ToolsOnlyResume: true,
		StateDir:        stateDir,
		testOnly:        testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(restoredStopped): %v", err)
	}
	defer restoredStopped.Close()
	restoredStopped.RestoreExternalPendingAskFromTranscript(writeTranscript(interruptedTurns))
	if q, st := restoredStopped.PendingAskSnapshot(); q != nil || len(st.Calls) != 0 {
		t.Fatalf("interrupted turn must not restore pending ask, got q:%+v st:%+v", q, st)
	}
}

func TestToolsOnlyCodeModeOnlySurfaceAndNonInteractiveAgentPlan(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	stateDir := t.TempDir()
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "claude"})

	// code_mode_only advertises run_code (and direct surface tools) while omitting read_file.
	codeSess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:         true,
		StateDir:          stateDir,
		CodeMode:          true,
		ToolMode:          ToolModeCodeModeOnly,
		CodeWorkerCommand: []string{"/bin/true"},
		testOnly:          testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(code_mode_only): %v", err)
	}
	defer codeSess.Close()
	var codeNames []string
	for _, def := range codeSess.ExternalToolDefinitions() {
		codeNames = append(codeNames, def.Name)
	}
	if !slices.Contains(codeNames, "run_code") {
		t.Fatalf("code_mode_only ExternalToolDefinitions missing run_code: %v", codeNames)
	}
	if slices.Contains(codeNames, "read_file") {
		t.Fatalf("code_mode_only ExternalToolDefinitions must omit read_file: %v", codeNames)
	}

	// Non-interactive ToolsOnly root with an agent defining default tasks buffers
	// the task plan in externalStartupContext instead of waking the idle session.
	pluginDir := makePluginDir(t, "plan-plugin")
	agentsDir := filepath.Join(pluginDir, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentMD := "---\nname: planner\ndescription: Planner agent\ntasks:\n  - description: Inspect repo\n    prompt: PLAN_STEP_SENTINEL_77\n---\nPlanner instructions.\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "planner.md"), []byte(agentMD), 0o644); err != nil {
		t.Fatal(err)
	}
	planSess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:      true,
		NonInteractive: true,
		StateDir:       stateDir,
		PluginDirs:     []string{pluginDir},
		AgentName:      "plan-plugin:planner",
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(non-interactive planner): %v", err)
	}
	defer planSess.Close()
	var autonomous int
	planSess.DrainExternalNotifications(func(_ ExternalNotification) error {
		autonomous++
		return nil
	})
	if autonomous != 0 {
		t.Fatalf("expected non-interactive agent task plan not to wake idle session, got %d autonomous notifications", autonomous)
	}
	contexts, _ := planSess.TakeExternalStartupContext()
	if len(contexts) == 0 || !strings.Contains(strings.Join(contexts, "\n"), "PLAN_STEP_SENTINEL_77") {
		t.Fatalf("expected TakeExternalStartupContext to carry agent task plan, got %q", contexts)
	}
}

type toolsOnlyRecoveryFixture struct {
	stateDir  string
	sessionID string
}

// droppedWatchSendsForTarget reads the dropped watch-send frames the jobs
// journal recorded for one watch target.
func droppedWatchSendsForTarget(t *testing.T, store *jobstore.Store, target string) []jobstore.Event {
	t.Helper()
	dropped, err := store.LoadEventsWhere(func(event *jobstore.Event) bool {
		return event.Kind == jobstore.EventWatchSendDropped &&
			event.WatchSend != nil && event.WatchSend.Key.WatchTarget == target
	})
	if err != nil {
		t.Fatalf("load dropped watch sends for %s: %v", target, err)
	}
	return dropped
}

// newToolsOnlyRecoveryFixture seeds a crashed ToolsOnly session's durable
// work: a lost running job, an unarmed terminal job, a lost callback watch,
// and a loose pending watch send.
func newToolsOnlyRecoveryFixture(t *testing.T) *toolsOnlyRecoveryFixture {
	t.Helper()
	start := time.Unix(1, 0).UTC()
	end := time.Unix(2, 0).UTC()
	now := time.Unix(100, 0).UTC()
	exitZero := 0
	f := &toolsOnlyRecoveryFixture{
		stateDir:  t.TempDir(),
		sessionID: identifier.MustNewSessionID(),
	}
	workDir := schema.SessionWorkDir(f.stateDir, f.sessionID)
	if err := os.MkdirAll(filepath.Join(workDir, "jobs"), 0o755); err != nil {
		t.Fatalf("mkdir session work dir: %v", err)
	}
	store := openJobJournal(t, workDir)
	seeded := []jobstore.Event{
		{
			Kind: jobstore.EventJobStarted, TS: start, JobID: "job_lost_resume",
			Type: jobstore.JobShell, Command: "sleep 1", Background: true,
			OwnerSessionID: f.sessionID, VisibleToSession: f.sessionID, StartedAt: &start,
		},
		{
			Kind: jobstore.EventJobStarted, TS: start, JobID: "job_terminal_resume",
			Type: jobstore.JobShell, Command: "true", Background: true,
			OwnerSessionID: f.sessionID, VisibleToSession: f.sessionID, StartedAt: &start,
		},
		{
			Kind: jobstore.EventJobFinished, TS: end, JobID: "job_terminal_resume",
			Status: jobstore.StatusCompleted, Reason: "exit_zero", ExitCode: &exitZero,
			EndedAt: &end, TerminalGen: "tg_terminal_resume",
		},
		{
			Kind: jobstore.EventWatchRegistered, WatchID: "watch_lost_resume",
			Watch: &jobstore.WatchEvent{
				Generation: "wg_lost_resume", OwnerSessionID: f.sessionID,
				VisibleSessionID: f.sessionID, Target: "job_lost_resume",
				ConfigHash: "hash_lost_resume",
			},
		},
	}
	seeded = append(seeded, restoredWatchSendPendingEvents(f.sessionID, "job_loose_resume", "loose_receiver_session", now)...)
	for _, event := range seeded {
		if err := store.Append(event); err != nil {
			_ = store.Close()
			t.Fatalf("seed job %s event %s: %v", event.JobID, event.Kind, err)
		}
	}
	closeJobJournal(t, store)
	return f
}

func (f *toolsOnlyRecoveryFixture) newSession(t *testing.T, resume bool) *Session {
	t.Helper()
	cfg := SessionConfig{
		ToolsOnly:       true,
		ToolsOnlyResume: resume,
		SessionID:       f.sessionID,
		StateDir:        f.stateDir,
		testOnly:        testConfig{skipGitSnapshot: true},
	}
	sess, err := NewSession(nil,
		provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "claude"}),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		cfg,
	)
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly resume=%v): %v", resume, err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func TestToolsOnlyResumeRecoversDurableRecoveryState(t *testing.T) {
	t.Parallel()

	t.Run("resumed session reloads and recovers its durable work", func(t *testing.T) {
		t.Parallel()
		f := newToolsOnlyRecoveryFixture(t)
		if err := saveQueues(f.stateDir, f.sessionID, []steeringMessage{{
			Text: "RESTORED_QUEUE_MARKER", Kind: events.SteeringKindNoteHandoff,
		}}); err != nil {
			t.Fatalf("seed queue: %v", err)
		}

		sess := f.newSession(t, true)

		_, lost, err := sess.jobManager.recordForRead("job_lost_resume")
		if err != nil {
			t.Fatalf("read lost job: %v", err)
		}
		if lost.Status != jobstore.StatusStopped || lost.Reason != "runtime_lost" {
			t.Fatalf("lost job = %+v, want stopped/runtime_lost", lost)
		}
		_, terminal, err := sess.jobManager.recordForRead("job_terminal_resume")
		if err != nil {
			t.Fatalf("read terminal job: %v", err)
		}
		if terminal.NotifyState != jobstore.NotifyPending {
			t.Fatalf("terminal job notify state = %q, want pending", terminal.NotifyState)
		}

		dropped := droppedWatchSendsForTarget(t, sess.jobManager.store, "job_loose_resume")
		if len(dropped) != 1 {
			t.Fatalf("dropped watch sends = %d, want 1", len(dropped))
		}

		var delivered []ExternalNotification
		sess.DrainExternalNotifications(func(n ExternalNotification) error {
			delivered = append(delivered, n)
			return nil
		})
		deliveredJobs := map[string]bool{}
		var steering []ExternalNotification
		for _, notification := range delivered {
			if notification.JobID != "" {
				deliveredJobs[notification.JobID] = true
				continue
			}
			steering = append(steering, notification)
		}
		for _, jobID := range []string{"job_lost_resume", "job_terminal_resume"} {
			if !deliveredJobs[jobID] {
				t.Fatalf("delivered notifications missing %s: %+v", jobID, delivered)
			}
		}
		if len(steering) < 2 || steering[0].Text != "RESTORED_QUEUE_MARKER" || steering[0].Kind != events.SteeringKindNoteHandoff {
			t.Fatalf("steering notifications = %+v, want restored queue entry first", steering)
		}
		var sawWatchNotice bool
		for _, notification := range steering[1:] {
			if notification.Kind == events.SteeringKindNotification {
				sawWatchNotice = true
			}
		}
		if !sawWatchNotice {
			t.Fatalf("steering notifications after restored queue = %+v, want the lost watch notice", steering[1:])
		}
	})

	t.Run("corrupt queue warns and recovery still runs", func(t *testing.T) {
		t.Parallel()
		f := newToolsOnlyRecoveryFixture(t)
		path := queuesFilePath(f.stateDir, f.sessionID)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir queue dir: %v", err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatalf("write corrupt queue: %v", err)
		}

		sess := f.newSession(t, true)
		if warnings := drainSessionWarnings(sess); len(warnings) == 0 {
			t.Fatal("corrupt queue reload emitted no warning")
		}
		_, lost, err := sess.jobManager.recordForRead("job_lost_resume")
		if err != nil {
			t.Fatalf("read lost job: %v", err)
		}
		if lost.Status != jobstore.StatusStopped || lost.Reason != "runtime_lost" {
			t.Fatalf("lost job = %+v, want stopped/runtime_lost", lost)
		}
	})

	t.Run("non-resumed session skips durable recovery", func(t *testing.T) {
		t.Parallel()
		f := newToolsOnlyRecoveryFixture(t)
		if err := saveQueues(f.stateDir, f.sessionID, []steeringMessage{{
			Text: "RESTORED_QUEUE_MARKER", Kind: events.SteeringKindNoteHandoff,
		}}); err != nil {
			t.Fatalf("seed queue: %v", err)
		}

		sess := f.newSession(t, false)
		if got := sess.SteeringQueueSnapshot(); len(got) != 0 {
			t.Fatalf("steering queue = %+v, want empty without ToolsOnlyResume", got)
		}
		_, running, err := sess.jobManager.recordForRead("job_lost_resume")
		if err != nil {
			t.Fatalf("read running job: %v", err)
		}
		if running.Status != jobstore.StatusRunning {
			t.Fatalf("non-resumed job = %+v, want running", running)
		}
		_, terminal, err := sess.jobManager.recordForRead("job_terminal_resume")
		if err != nil {
			t.Fatalf("read terminal job: %v", err)
		}
		if terminal.NotifyState == jobstore.NotifyPending {
			t.Fatalf("non-resumed terminal job notify state = %q, want unarmed", terminal.NotifyState)
		}
		dropped := droppedWatchSendsForTarget(t, sess.jobManager.store, "job_loose_resume")
		if len(dropped) != 0 {
			t.Fatalf("non-resumed dropped watch sends = %d, want 0", len(dropped))
		}
	})
}

func TestToolsOnlyExternalNotesSyncAndURLRemove(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(workDir)
	t.Cleanup(env.Cleanup)
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{
		HarnessID: "test-harness",
	})
	sess, err := NewSession(nil, prof, env, SessionConfig{
		ToolsOnly: true,
		StateDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	entry := schema.SessionURL{
		ID:      "url-1",
		URL:     "https://saved.test/a",
		Label:   "doc",
		AddedBy: "agent",
		AddedAt: 1700000000,
	}
	sess.SyncExternalNotes("ext-human", "ext-agent", []schema.SessionURL{entry})
	if human, agent, urls, _ := sess.notesProjectionSnapshot(); human != "ext-human" || agent != "ext-agent" || len(urls) != 1 || urls[0] != entry {
		t.Fatalf("after SyncExternalNotes = (%q, %q, %+v)", human, agent, urls)
	}

	sess.SyncExternalHumanNote("ext-human-2")
	if human, agent, urls, _ := sess.notesProjectionSnapshot(); human != "ext-human-2" || agent != "ext-agent" || len(urls) != 1 || urls[0] != entry {
		t.Fatalf("after SyncExternalHumanNote = (%q, %q, %+v)", human, agent, urls)
	}

	if removed, err := sess.RunExternalURLRemove(entry.ID, func() (bool, error) { return false, nil }); err != nil || removed {
		t.Fatalf("RunExternalURLRemove(false, nil) = (%v, %v)", removed, err)
	}
	if _, _, urls, _ := sess.notesProjectionSnapshot(); len(sess.SessionURLsForTest()) != 1 || len(urls) != 1 {
		t.Fatalf("noop RunExternalURLRemove modified state: staged=%+v committed=%+v", sess.SessionURLsForTest(), urls)
	}

	persistErr := errors.New("persist failed")
	if removed, err := sess.RunExternalURLRemove(entry.ID, func() (bool, error) { return true, persistErr }); !errors.Is(err, persistErr) || !removed {
		t.Fatalf("RunExternalURLRemove(err) = (%v, %v)", removed, err)
	}
	if _, _, urls, _ := sess.notesProjectionSnapshot(); len(sess.SessionURLsForTest()) != 1 || len(urls) != 1 {
		t.Fatalf("failed RunExternalURLRemove modified state: staged=%+v committed=%+v", sess.SessionURLsForTest(), urls)
	}

	if removed, err := sess.RunExternalURLRemove(entry.ID, func() (bool, error) { return true, nil }); err != nil || !removed {
		t.Fatalf("RunExternalURLRemove(true, nil) = (%v, %v)", removed, err)
	}
	if _, _, urls, _ := sess.notesProjectionSnapshot(); len(sess.SessionURLsForTest()) != 0 || len(urls) != 0 {
		t.Fatalf("RunExternalURLRemove left entry: staged=%+v committed=%+v", sess.SessionURLsForTest(), urls)
	}
}
