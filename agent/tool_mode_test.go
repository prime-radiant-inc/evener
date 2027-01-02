package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/registry"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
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

func TestDelegateAdvertisesAgentTypeEnum(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sess.plugins.agents = map[string]plugin.Agent{
		"implementer": {Name: "implementer", Description: "implement"},
		"root-manager": {Name: "root-manager", Description: "manage agents", Tools: []string{
			"delegate",
		}},
		"explorer": {Name: "explorer", Description: "explore"},
	}
	sess.rebuildToolDefsCache()

	var delegate *llm.ToolDefinition
	defs := sess.ToolDefinitions()
	for i := range defs {
		if defs[i].Name == "delegate" {
			delegate = &defs[i]
			break
		}
	}
	if delegate == nil {
		t.Fatal("delegate not advertised")
	}

	props := delegate.Parameters["properties"].(map[string]any)
	agentType := props["agent_type"].(map[string]any)
	enum, ok := agentType["enum"].([]string)
	if !ok {
		t.Fatalf("agent_type enum = %T(%v), want []string", agentType["enum"], agentType["enum"])
	}
	// With allowance=2 (MaxSubagentDepth=2), the delegate-listing root-manager
	// type is grantable and must appear in the enum alongside non-delegate types.
	want := []string{"explorer", "implementer", "root-manager"}
	if !slices.Equal(enum, want) {
		t.Fatalf("agent_type enum = %v, want %v", enum, want)
	}
}

// TestAgentTypeRosterKeyedOnAllowance verifies that the roster is listed while
// the session may start delegates (allowance > 0), that it is filtered out at
// allowance 0, and that each role's advertised tools are the ones the session's
// default grant actually gives the child.
func TestAgentTypeRosterKeyedOnAllowance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	makeSession := func(allowance int) *Session {
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			MaxSubagentDepth: 1, // root default
		})
		if err != nil {
			t.Fatal(err)
		}
		// Override allowance directly (same-package test).
		sess.mu.Lock()
		sess.delegationAllowance = allowance
		sess.mu.Unlock()
		sess.plugins.agents = map[string]plugin.Agent{
			"implementer": {Name: "implementer", Description: "implement"},
			"coordinator": {Name: "coordinator", Description: "coordinates agents", Tools: []string{
				"delegate",
			}},
			"explorer": {Name: "explorer", Description: "explore"},
			"all":      {Name: "all", Description: "every tool", AllTools: true},
		}
		return sess
	}

	t.Run("allowance=1 advertises leaf tools", func(t *testing.T) {
		sess := makeSession(1)
		defer sess.Close()

		entries := sess.availableAgentEntries()
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name)
		}

		if !slices.Contains(names, "coordinator") {
			t.Errorf("availableAgentEntries: delegate-listing type %q missing at allowance=1; got %v", "coordinator", names)
		}

		typeNames := sess.delegateAgentTypeNames()
		if !slices.Contains(typeNames, "coordinator") {
			t.Errorf("delegateAgentTypeNames: delegate-listing type %q missing at allowance=1; got %v", "coordinator", typeNames)
		}

		// defaultDelegateGrant(1) is 0, so every delegate started here is a leaf:
		// the roles this roster offers must not claim the tools a leaf loses.
		for _, role := range []string{"coordinator", "all"} {
			tools := sess.defaultToolNamesForAgent(sess.plugins.agents[role])
			for _, name := range []string{"delegate", "manage_worktree", "model_list"} {
				if slices.Contains(tools, name) {
					t.Errorf("%s advertises %s at allowance=1, but a delegate started here gets allowance 0; tools %v", role, name, tools)
				}
			}
		}
		// The all-tools role's capability set must not advertise tools every
		// subagent loses at session init (#6080).
		if sess.reg.Get("urls_add") == nil {
			t.Fatal("session registry has no urls_add; the roster fixture cannot prove the strip")
		}
		allTools := sess.defaultToolNamesForAgent(sess.plugins.agents["all"])
		for _, tool := range []string{"ask_user", "urls_add", "urls_remove"} {
			if slices.Contains(allTools, tool) {
				t.Errorf("all-tools roster advertises %q; tools %v", tool, allTools)
			}
		}
	})

	t.Run("allowance=2 advertises delegation tools", func(t *testing.T) {
		sess := makeSession(2)
		defer sess.Close()

		// defaultDelegateGrant(2) is 1, so a delegate started here delegates in
		// turn and the roster must say so for the roles that carry the tool.
		coordinatorTools := sess.defaultToolNamesForAgent(sess.plugins.agents["coordinator"])
		if !slices.Contains(coordinatorTools, "delegate") {
			t.Errorf("coordinator does not advertise delegate at allowance=2; tools %v", coordinatorTools)
		}
		allTools := sess.defaultToolNamesForAgent(sess.plugins.agents["all"])
		for _, name := range []string{"delegate", "manage_worktree", "model_list"} {
			if !slices.Contains(allTools, name) {
				t.Errorf("all does not advertise %s at allowance=2; tools %v", name, allTools)
			}
		}
	})

	t.Run("allowance=0 filters delegate-listing type", func(t *testing.T) {
		sess := makeSession(0)
		defer sess.Close()

		entries := sess.availableAgentEntries()
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name)
		}

		if len(names) != 0 {
			t.Fatalf("availableAgentEntries: allowance=0 should advertise no agents; got %v", names)
		}
		if slices.Contains(names, "coordinator") {
			t.Errorf("availableAgentEntries: delegate-listing type %q should be absent at allowance=0; got %v", "coordinator", names)
		}

		typeNames := sess.delegateAgentTypeNames()
		if len(typeNames) != 0 {
			t.Fatalf("delegateAgentTypeNames: allowance=0 should advertise no agent types; got %v", typeNames)
		}
		if slices.Contains(typeNames, "coordinator") {
			t.Errorf("delegateAgentTypeNames: delegate-listing type %q should be absent at allowance=0; got %v", "coordinator", typeNames)
		}

		// A leaf grants nothing, so its roster claims no delegation tools.
		coordinatorTools := sess.defaultToolNamesForAgent(sess.plugins.agents["coordinator"])
		if slices.Contains(coordinatorTools, "delegate") {
			t.Errorf("coordinator roster advertises delegate at allowance=0; tools %v", coordinatorTools)
		}
	})
}

func TestDelegateSurfaceUsesAgentRegistryCapabilities(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 2,
		testOnly: testConfig{
			sandboxProber: bwrapCapableProber(dir),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	defs := sess.ToolDefinitions()
	var delegate *llm.ToolDefinition
	for i := range defs {
		if defs[i].Name == "delegate" {
			delegate = &defs[i]
			break
		}
	}
	if delegate == nil {
		t.Fatal("delegate not advertised")
	}
	props := delegate.Parameters["properties"].(map[string]any)
	agentType := props["agent_type"].(map[string]any)
	enum, ok := agentType["enum"].([]string)
	if !ok {
		t.Fatalf("agent_type enum = %T(%v), want []string", agentType["enum"], agentType["enum"])
	}
	if want := sess.delegateAgentTypeNames(); !slices.Equal(enum, want) {
		t.Fatalf("agent_type enum = %v, want registry names %v", enum, want)
	}

	sandboxParam := props["sandbox"].(map[string]any)
	sandboxEnum, ok := sandboxParam["enum"].([]string)
	if !ok {
		t.Fatalf("sandbox enum = %T(%v), want []string", sandboxParam["enum"], sandboxParam["enum"])
	}
	wantSandboxEnum := []string{
		sandbox.ModeOff.String(),
		sandbox.ModeReadOnly.String(),
		sandbox.ModeReadOnly.String() + "+nonet",
		sandbox.ModeWorkspaceWrite.String(),
		sandbox.ModeWorkspaceWrite.String() + "+nonet",
		sandbox.ModeRestricted.String(),
		sandbox.ModeRestricted.String() + "+nonet",
	}
	if !slices.Equal(sandboxEnum, wantSandboxEnum) {
		t.Fatalf("sandbox enum = %v, want %v", sandboxEnum, wantSandboxEnum)
	}
	if _, hasNet := props["sandbox_net"]; hasNet {
		t.Fatal("sandbox_net property should not exist in the combined-enum schema")
	}

	data, _ := sess.buildPromptData(sess.currentEnv())
	entryNames := make([]string, 0, len(data.AvailableAgents))
	for _, entry := range data.AvailableAgents {
		entryNames = append(entryNames, entry.Name)
	}
	if !slices.Equal(entryNames, enum) {
		t.Fatalf("available-agents typed input = %v, want schema enum %v", entryNames, enum)
	}
	explorerTools := delegateToolsForRegisteredAgent(t, sess, "explorer")
	defaultTools := delegateToolsForRegisteredAgent(t, sess, "default")
	if !slices.Contains(explorerTools, "shell") || slices.Contains(explorerTools, "write_file") {
		t.Fatalf("explorer tools = %v, want shell without write_file", explorerTools)
	}
	if !slices.Contains(defaultTools, "write_file") {
		t.Fatalf("default tools = %v, want write_file", defaultTools)
	}
	for name, tools := range map[string][]string{"explorer": explorerTools, "default": defaultTools} {
		if slices.Contains(tools, "ask_user") {
			t.Fatalf("%s tools = %v, ask_user is root-only", name, tools)
		}
	}
}

func TestDelegateCallResponseReportsSelectedAgentCapabilities(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	wantTools := root.providerVisibleToolNames(delegateToolsForRegisteredAgent(t, root, "explorer"))

	call := root.reg.ExecuteCall(context.Background(), root.currentEnv(), llm.ToolCallData{
		ID:   "delegate-capability-response",
		Name: "delegate",
		Arguments: json.RawMessage(`{
			"prompt":"TASK_SENTINEL",
			"agent_type":"explorer"
		}`),
	})
	if call.IsError {
		t.Fatalf("delegate call: %s", call.Output)
	}
	var state delegateCreateResult
	if err := json.Unmarshal(toolResultJSON(call), &state); err != nil {
		t.Fatalf("decode delegate result: %v", err)
	}
	if state.AgentType != "explorer" {
		t.Fatalf("delegate result agent_type = %q, want explorer", state.AgentType)
	}
	if !slices.Equal(state.Tools, wantTools) {
		t.Fatalf("delegate result tools = %v, want registry-derived %v", state.Tools, wantTools)
	}
	if state.Sandbox == nil || state.Sandbox.Mode != "read-only" || !state.Sandbox.Network {
		t.Fatalf("delegate result sandbox = %#v, want effective read-only sandbox with network", state.Sandbox)
	}
}

func delegateToolsForRegisteredAgent(t *testing.T, sess *Session, name string) []string {
	t.Helper()
	agent, ok := sess.plugins.agents[name]
	if !ok {
		t.Fatalf("agent registry missing %q", name)
	}
	grant := newSubagentToolGrant(&agent, false, "", sess.reg.RegisteredNames(), sess.reg, sess.resultToolName())
	return grant.ceiling(nil, nil)
}

func TestCoreToolNamesAreSortedNonEmptyAndKnown(t *testing.T) {
	t.Parallel()
	names, err := CoreToolNames()
	if err != nil {
		t.Fatalf("CoreToolNames: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("expected at least one core tool name")
	}
	if !slices.IsSorted(names) {
		t.Fatalf("names not sorted: %v", names)
	}
	// read_file is a stable core tool with a schema; its presence guards against
	// the standup silently registering nothing.
	found := false
	for _, n := range names {
		if n == "read_file" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected read_file among core tools, got %v", names)
	}
}

// CoreToolNames stands up a throwaway session no hub will ever archive, so it
// removes the session's scratch tree itself rather than leaving one per call.
func TestCoreToolNamesLeavesNoScratchTree(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if _, err := CoreToolNames(); err != nil {
		t.Fatalf("CoreToolNames: %v", err)
	}
	left, err := filepath.Glob(filepath.Join(sandbox.UserTempDir(tmp), "scratch", "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("CoreToolNames left scratch trees %v", left)
	}
}

// A temp directory that cannot be created is reported with its cause, and no
// names are returned. Not parallel: it points TMPDIR at a missing directory.
func TestCoreToolNamesReportsAnUnusableTempDir(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	names, err := CoreToolNames()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CoreToolNames error = %v, want one wrapping fs.ErrNotExist", err)
	}
	if names != nil {
		t.Fatalf("CoreToolNames returned %v alongside an error", names)
	}
}

// TestSessionRegisteredToolsDocumentParameters audits the registration seam:
// every tool a session actually registers must document every parameter,
// including tools defined outside the Def* constructors (compact_context
// today) and any future inline-schema tool. The constructor-level gate in
// agent/internal/tool cannot see these, so a tool registered here but
// omitted there would otherwise ship bare parameters with both gates green.
func TestSessionRegisteredToolsDocumentParameters(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	defs := s.reg.Definitions()
	if len(defs) < 20 {
		t.Fatalf("session registered only %d tools; the production path should register the full builtin set", len(defs))
	}
	for _, def := range defs {
		if missing := tool.UndocumentedProperties(def); len(missing) > 0 {
			t.Errorf("%s parameters carry no description: %s", def.Name, strings.Join(missing, ", "))
		}
	}
}

// descriptionMentions asserts desc carries n at a word boundary, so a longer
// number containing the same digits (10000 vs 1000) cannot satisfy the pin.
func descriptionMentions(desc string, n int) bool {
	return regexp.MustCompile(`\b` + strconv.Itoa(n) + `\b`).MatchString(desc)
}

// The registry's map order used to leak into the advertised list, which is both the
// provider's tool list and the system prompt's "Currently callable tools", so a
// session rebuilt from the same configuration advertised the registry-only
// tools in a different order. Rebuilding the cache re-ranges the registry map,
// so an unsorted Definitions yields a different name order on the next build.
func TestSessionToolDefinitionsStayOrderedAcrossRebuilds(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for _, name := range []string{"apricot_probe", "banana_probe", "walnut_probe", "zebra_probe"} {
		if err := s.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        name,
				Description: "a registry-only tool",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
	}
	s.rebuildToolDefsCache()
	first := toolNamesFromDefinitions(s.ToolDefinitions())
	// Each rebuild re-ranges the registry map, so five comparisons make an
	// accidental match between two random orders negligible.
	for i := range 5 {
		s.rebuildToolDefsCache()
		if got := toolNamesFromDefinitions(s.ToolDefinitions()); !slices.Equal(got, first) {
			t.Fatalf("rebuild %d advertised a different tool order:\nfirst = %v\n  got = %v", i, first, got)
		}
	}
}

// The start event's description is the call's own "intent" string. The args
// are decoded the way execTool decodes them, so a non-string intent arrives as
// the JSON type the model sent, and another key such as a shell call's
// "description" is never promoted in its place.
func TestToolStartDescriptionPromotesOnlyAStringIntent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args string
		want string
	}{
		{"whitespace-only intent is kept as sent", `{"intent":"  "}`, "  "},
		{"numeric intent is ignored", `{"intent":42}`, ""},
		{"description is not an intent", `{"description":"run the build"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var args map[string]any
			if err := json.Unmarshal([]byte(tt.args), &args); err != nil {
				t.Fatal(err)
			}
			if got := toolStartDescription(args); got != tt.want {
				t.Fatalf("toolStartDescription(%s) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

// assertToolAdvertisementIsComplete checks that one advertised version carries
// matching parts: the measured size of exactly its own list, and a full schema
// beside every deferred stub and a stub beside every full schema.
func assertToolAdvertisementIsComplete(t *testing.T, a toolcatalog.Advertisement) {
	t.Helper()
	if got, want := a.JSONBytes, serializeToolDefsSize(t, a.Advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want the serialized list's %d", got, want)
	}
	isStub := func(td llm.ToolDefinition) bool {
		additional, _ := td.Parameters["additionalProperties"].(bool)
		return td.Description == "" && additional
	}
	stubs := map[string]bool{}
	for _, td := range a.Advertised {
		if isStub(td) {
			stubs[td.Name] = true
		}
	}
	if len(stubs) != len(a.DeferredFull) {
		t.Fatalf("advertised %d deferred stubs, but the version carries %d full schemas", len(stubs), len(a.DeferredFull))
	}
	for canonical, full := range a.DeferredFull {
		if !stubs[full.Name] {
			t.Fatalf("deferred tool %q has a full schema under wire name %q but no advertised stub", canonical, full.Name)
		}
		if full.Name == "" || full.Description == "" {
			t.Fatalf("deferred tool %q carries no provider-facing schema", canonical)
		}
	}
}

// TestToolAdvertisementRebuildInstallsOneVersion pins the owner's contract on
// the real rebuild path: a rebuild measures and installs a complete version
// under the session lock, advances the generation, and leaves the version a
// reader already holds unchanged.
func TestToolAdvertisementRebuildInstallsOneVersion(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	before := s.toolAdvert
	s.mu.Unlock()
	if before.Generation == 0 {
		t.Fatal("fixture session installed no tool advertisement")
	}
	if len(before.Advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	assertToolAdvertisementIsComplete(t, before)

	public := s.ToolDefinitions()
	public[0].Name = "mutated_through_copy"
	s.mu.Lock()
	untouched := s.toolAdvert.Advertised[0].Name
	s.mu.Unlock()
	if untouched == "mutated_through_copy" {
		t.Fatal("ToolDefinitions handed out the advertised list itself rather than a copy")
	}
	if untouched != before.Advertised[0].Name {
		t.Fatalf("advertised first tool changed from %q to %q without a rebuild", before.Advertised[0].Name, untouched)
	}

	s.registerTool("advert_probe_tool", "test-only: measures advertised versions", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if got, want := after.Generation, before.Generation+1; got != want {
		t.Fatalf("generation after rebuild = %d, want %d", got, want)
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.JSONBytes <= before.JSONBytes {
		t.Fatalf("advertised jsonBytes after adding a tool = %d, want more than %d", after.JSONBytes, before.JSONBytes)
	}
	if !hasToolDef(after.Advertised, "advert_probe_tool") {
		t.Fatal("newly registered tool is not advertised after the rebuild")
	}
	// The version captured before the rebuild keeps describing its own list.
	assertToolAdvertisementIsComplete(t, before)
	if hasToolDef(before.Advertised, "advert_probe_tool") {
		t.Fatal("the earlier version absorbed a tool registered after it was captured")
	}
}

// Clearing a goal retires its tool and the measurement of the larger list.
func TestToolAdvertisementResetClearsAndAdvances(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := s.SetGoal(tripwireCtx(t), "review files"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	before := s.toolAdvert
	s.mu.Unlock()
	if err := s.ClearGoal(); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if !hasToolDef(before.Advertised, "update_goal") || hasToolDef(after.Advertised, "update_goal") {
		t.Fatal("clearing the goal did not retire update_goal")
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.Generation <= before.Generation || after.JSONBytes >= before.JSONBytes {
		t.Fatalf("generation %d -> %d, advertised bytes %d -> %d", before.Generation, after.Generation, before.JSONBytes, after.JSONBytes)
	}
}

// serializeToolDefsSize measures a definition list the way the estimator
// bills it, independently of the cache under test.
func serializeToolDefsSize(t *testing.T, defs any) int {
	t.Helper()
	b, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal tool defs: %v", err)
	}
	return len(b)
}

// TestCachedToolDefsJSONBytesTracksTheCachedList pins the cache's one
// invariant: the byte count a request stamps is exactly the serialized length
// of the tool list beside it. A rebuild that changes the list without
// re-measuring it would price every later round from a stale length, which
// silently changes the estimate rather than merely serving a stale cache
// (#6406).
func TestCachedToolDefsJSONBytesTracksTheCachedList(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	advert := s.toolAdvert
	if len(advert.Advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	if got, want := advert.JSONBytes, serializeToolDefsSize(t, advert.Advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want %d", got, want)
	}
	before := advert.JSONBytes

	// registerTool is the lifecycle path that grows the advertised list at
	// runtime; it rebuilds the cache, so the byte count must move with it.
	s.registerTool("byte_probe_tool", "test-only: measures cache invalidation", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	advert = s.toolAdvert
	s.mu.Unlock()
	defs, bytes := advert.Advertised, advert.JSONBytes
	if got, want := bytes, serializeToolDefsSize(t, defs); got != want {
		t.Fatalf("after registering a tool advertised jsonBytes = %d, want %d", got, want)
	}
	if bytes <= before {
		t.Fatalf("after registering a tool advertised jsonBytes = %d, want more than %d", bytes, before)
	}

	// A request built from that snapshot carries exactly the cached length.
	built := s.buildModelRequest(s.currentProfile(), "sys", nil, defs, "", bytes)
	if built.ToolsJSONBytes != bytes {
		t.Fatalf("built request ToolsJSONBytes = %d, want the cached %d", built.ToolsJSONBytes, bytes)
	}
	if len(built.Tools) == 0 {
		t.Fatal("built request carried no tools")
	}
}

// TestPreparedRoundRequestCarriesTheToolByteStamp covers what the builder test
// above cannot: that the real per-round path threads the session's cached
// length into the request it prepares. Without this, dropping the snapshot in
// prepareModelRequestWithError would silently restore the per-round marshal
// with every other test still green — the estimate stays correct, only its
// cost returns (#6406).
func TestPreparedRoundRequestCarriesTheToolByteStamp(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.toolAdvert.JSONBytes <= 0 {
		t.Fatalf("fixture session cached no tool byte length")
	}
	var timings events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if len(req.Tools) == 0 {
		t.Fatal("prepared request carried no tools")
	}
	if got, want := req.ToolsJSONBytes, serializeToolDefsSize(t, req.Tools); got != want {
		t.Fatalf("prepared request ToolsJSONBytes = %d, want the serialized list's %d", got, want)
	}
	// The stamp must price the same request the marshal would: compare against
	// the same request stripped of its stamp.
	unstamped := req
	unstamped.ToolsJSONBytes = 0
	if got, want := llm.EstimateInputTokensForResolved(s.currentProfile().Resolved(), req).Tokens,
		llm.EstimateInputTokensForResolved(s.currentProfile().Resolved(), unstamped).Tokens; got != want {
		t.Fatalf("stamped estimate = %d, want the unstamped %d", got, want)
	}
}

// A registration rejected for a built-in tool must fail session construction
// rather than leaving the session silently without that tool.
func TestCoreToolRegistrationFailuresReachSessionConstruction(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"edit_file", "list_dir", "apply_patch",
		"job_status", "read_transcript",
		"ask_user", "use_skill", "compact_context", "update_goal",
		"notes_agent_set", "urls_add", "urls_remove", "notes_read",
		"task_list", "web_fetch", "doctor_evener", "manage_worktree",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := minimalTestSessionConfig(t)
			seen := false
			cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
				if rt.Definition.Name == name {
					seen = true
					rt.Definition.Name = "invalid tool name"
				}
				return reg.Register(rt)
			}
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
			if sess != nil {
				sess.Close()
			}
			if !seen {
				t.Fatalf("registration of %q did not reach the session's registration seam", name)
			}
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
				t.Fatalf("NewSession error for rejected %q = %v, want *llm.ConfigurationError", name, err)
			}
		})
	}
}

// A failed dispose-only manage_worktree replacement fails session construction
// rather than leaving the full worktree surface in place.
func TestDisposeOnlyWorktreeRegistrationFailureReachesSessionConstruction(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "exited.marker")
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.isolation = "worktree"
	cfg.spawn.delegationAllowance = 1
	cfg.MCPInline = []string{"intgsvc:" + bin + " " + marker}
	registrations := 0
	cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
		if rt.Definition.Name == "manage_worktree" {
			registrations++
			if registrations == 2 {
				rt.Definition.Name = "invalid tool name"
			}
		}
		return reg.Register(rt)
	}
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
	if sess != nil {
		sess.Close()
	}
	if registrations != 2 {
		t.Fatalf("manage_worktree registered %d times, want the dispose-only replacement to be attempted", registrations)
	}
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("NewSession error for rejected dispose-only manage_worktree = %v, want *llm.ConfigurationError", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("MCP server exit marker %s missing after synchronous cleanup: %v", marker, statErr)
	}
}

func TestSkippedToolResultCarriesTheReasonAndIdentity(t *testing.T) {
	call := llm.ToolCallData{ID: "skipped", Name: "probe"}
	reason := errors.New("injected-skip-reason")
	got := toolexec.SkippedToolResult(call, reason)
	if !got.IsError || got.CallID != call.ID || got.ToolName != call.Name || !strings.Contains(got.Output, reason.Error()) {
		t.Fatalf("skipped result = %#v, want an error for the call naming its reason", got)
	}
}

// A hook's updatedInput overlays the call's own arguments; the rest are kept.
func TestApplyUpdatedToolInputMergesIntoTheOriginalArguments(t *testing.T) {
	call := llm.ToolCallData{Arguments: json.RawMessage(`{"before":"kept","both":"old"}`)}
	if err := toolexec.ApplyUpdatedToolInput(&call, tool.RegisteredTool{}, map[string]any{"after": "added", "both": "new"}); err != nil {
		t.Fatal(err)
	}
	var merged map[string]any
	if err := json.Unmarshal(call.Arguments, &merged); err != nil || merged["before"] != "kept" || merged["after"] != "added" || merged["both"] != "new" {
		t.Fatalf("merged arguments = %s (%v)", call.Arguments, err)
	}
}

func TestChildSessionSharesItsSpawnedTaskStore(t *testing.T) {
	dir := t.TempDir()
	shared := taskpkg.NewTaskStore(dir, "owner")
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.spawn.sharedTaskStore = shared
	child := newSession(t, withConfig(cfg))
	if child.getOrCreateTaskStore() != shared {
		t.Fatal("the child created its own task store instead of using the shared one")
	}
	if _, err := shared.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "shared", Prompt: "shared"}}); err != nil {
		t.Fatal(err)
	}
	if tasks := child.Tasks(); len(tasks) != 1 || tasks[0].Description != "shared" {
		t.Fatalf("child tasks = %#v, want the shared store's task", tasks)
	}
}

// regTool builds a RegisteredTool with a no-op executor so registration succeeds.
func regTool(def llm.ToolDefinition) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: def,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}
}

// prepareNamedCall prepares call against its own registered tool under the
// session's ordinary result tool and empty finish reason.
func prepareNamedCall(call llm.ToolCallData, registered *tool.RegisteredTool) toolexec.PrepareResult {
	return toolexec.PrepareToolCall(call, registered, []string{call.Name}, call.Name, "communicate", "")
}

// TestToolDeps_ShellTimeoutClamp drives the shell tool through registerShellTools
// with a fake toolDeps (no real *Session). It proves the seam: the handler reads
// its timeout policy from deps.cmdTimeouts and clamps an over-long request to the
// max, with the clamped value reaching the environment's ExecCommand.
func TestToolDeps_ShellTimeoutClamp(t *testing.T) {
	t.Parallel()
	// Shell has no per-call wait knob (its wait knob is `background`), so the
	// session default command timeout is the value clamped to maxTimeout.
	run := func(t *testing.T, defTimeout, maxTimeout, want int) {
		t.Helper()
		deps := &toolDeps{
			cmdTimeouts: func() (int, int) { return defTimeout, maxTimeout },
		}
		reg := tool.NewRegistry()
		if err := registerShellTools(reg, nil, deps); err != nil {
			t.Fatalf("registerShellTools: %v", err)
		}
		env := &captureEnv{wd: "/work"}
		res := reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "c1",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo hi"}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %q", res.Output)
		}
		if got := env.LastTimeoutMS(); got != want {
			t.Fatalf("timeout: got %d, want %d", got, want)
		}
	}

	// Default above the max is clamped to the max.
	t.Run("default clamped to max", func(t *testing.T) { run(t, 120_000, 30_000, 30_000) })
	// Default below the max is used as-is.
	t.Run("default under max", func(t *testing.T) { run(t, 5_000, 30_000, 5_000) })
}

func TestToolDeps_ReadBeforeWriteWarning(t *testing.T) {
	t.Parallel()

	write := func(readFirst bool) string {
		t.Helper()
		s := newSession(t, withDir(t.TempDir()))
		env := s.currentEnv()
		if _, err := env.WriteFile("target.txt", "a"); err != nil {
			t.Fatal(err)
		}
		if readFirst {
			read := callRegisteredTool(t, s.reg, env, "read_file", `{"file_path":"target.txt"}`)
			if read.IsError {
				t.Fatal(read.Output)
			}
		}
		result := callRegisteredTool(t, s.reg, env, "write_file", `{"file_path":"target.txt","content":"b"}`)
		if result.IsError || result.Output == "" {
			t.Fatalf("write_file: %+v", result)
		}
		return result.Output
	}

	unread, read := write(false), write(true)
	if unread == read || !strings.HasSuffix(unread, read) {
		t.Fatalf("expected a warning prefix only for the unread file: unread=%q, read=%q", unread, read)
	}
}

func TestToolDeps_WriteFileCreditsEditFile(t *testing.T) {
	t.Parallel()

	// The environment returns the same operation summaries without tool warnings.
	control := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(control.Cleanup)
	created, err := control.WriteFile("target.txt", "a")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := control.EditFile("target.txt", "a", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(priorTool string) string {
		t.Helper()
		s := newSession(t, withDir(t.TempDir()))
		env := s.currentEnv()
		if priorTool == "write_file" {
			write := callRegisteredTool(t, s.reg, env, "write_file", `{"file_path":"target.txt","content":"a"}`)
			if write.IsError || write.Output != created {
				t.Fatalf("creation = %q, want %q", write.Output, created)
			}
		} else if _, err := env.WriteFile("target.txt", "a"); err != nil {
			t.Fatal(err)
		}
		if priorTool == "read_file" {
			read := callRegisteredTool(t, s.reg, env, "read_file", `{"file_path":"target.txt"}`)
			if read.IsError {
				t.Fatal(read.Output)
			}
		}
		result := callRegisteredTool(t, s.reg, env, "edit_file", `{"file_path":"target.txt","edits":[{"old_string":"a","new_string":"b"}]}`)
		if result.IsError || result.Output == "" {
			t.Fatalf("edit_file: %+v", result)
		}
		return result.Output
	}

	external, written, read := edit(""), edit("write_file"), edit("read_file")
	if written != edited || read != edited || external == edited || !strings.HasSuffix(external, edited) {
		t.Fatalf("edit after external write=%q, write_file=%q, read_file=%q, raw=%q", external, written, read, edited)
	}
}

// The ACP server passes a client's arguments to these decoders without a schema
// check, so the decoders refuse the malformed shapes themselves.
func TestDecodeTaskListArgsRejectsMalformedArguments(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"add entry that is not an object":    {"add": []any{"bad"}},
		"update entry that is not an object": {"update": []any{"bad"}},
		"retired action argument":            {"action": "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			if adds, updates, err := DecodeTaskListArgs(args, false); err == nil {
				t.Fatalf("accepted %#v as adds %#v and updates %#v", args, adds, updates)
			}
		})
	}
}

func TestDecodeMemoryEditsRejectsANonBooleanReplaceAll(t *testing.T) {
	args := map[string]any{"edits": []any{map[string]any{"old_string": "a", "new_string": "b", "replace_all": "yes"}}}
	if edits, err := DecodeMemoryEdits(args); err == nil {
		t.Fatalf("accepted a non-boolean replace_all as %#v", edits)
	}
}

func TestPrepareToolCallForAnUnknownToolSynthesizesAnIDAndReportsTheError(t *testing.T) {
	call := llm.ToolCallData{Arguments: []byte(`{"x":1}`)}
	got := toolexec.PrepareToolCall(call, nil, []string{"known"}, "missing", "communicate", "")
	if got.Call.ID == "" {
		t.Fatal("a call without an id was left without one")
	}
	if got.PrevalErr == "" {
		t.Fatal("an unknown tool produced no error for the model")
	}
}

func TestChangeStringsEncodeKindFieldAndDetail(t *testing.T) {
	got := toolexec.ChangeStrings([]repair.Change{{Kind: repair.ChangeKind("fixture"), Field: "x", Detail: "y"}})
	if len(got) != 1 || got[0] != "fixture:x:y" {
		t.Fatalf("toolexec.ChangeStrings = %q, want kind:field:detail", got)
	}
}

// writeTestFile writes content creating parent dirs.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeDoctorFixtureSession(t *testing.T, bucket string) string {
	t.Helper()
	sid := identifier.MustNewSessionID()
	transcripttest.WriteTranscript(t, bucket, sid)
	return sid
}

func doctorToolForTest(t *testing.T, stateHome string) *tool.RegisteredTool {
	t.Helper()
	sess := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(stateHome))
	rt := sess.reg.Get("doctor_evener")
	if rt == nil {
		t.Fatal("session has no doctor_evener tool")
	}
	return rt
}

// TestDoctorEvener_LocateResolvesSelector proves the tool executes a locate
// against the session's own state root with no state_dir argument: the
// invocation class that failed with `evener: command not found` when the
// skill shelled out.
func TestDoctorEvener_LocateResolvesSelector(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command":  "locate",
		"selector": sid,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if paths.SessionID != sid {
		t.Errorf("session_id = %q, want fixture sid %q", paths.SessionID, sid)
	}
	if !strings.HasSuffix(paths.TranscriptPath, sid+".transcript.jsonl") {
		t.Errorf("transcript_path = %q, want flat SID-prefixed path", paths.TranscriptPath)
	}
}

// The registry uses ReadOnly for parallel batching and Limit for rendering.
func TestDoctorEvener_ReadOnlyEnforced(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	rt := doctorToolForTest(t, stateHome)
	if !rt.ReadOnly {
		t.Fatal("doctor_evener must be registered ReadOnly:true")
	}
	if want := (schema.ToolOutputLimit{MaxChars: transcripttool.MaxChars, Strategy: schema.TruncTail}); rt.Limit != want {
		t.Errorf("doctor_evener output limit = %+v, want %+v", rt.Limit, want)
	}
}

// TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets proves the
// daemon's own invocation shape (the session's state dir is its project
// bucket directory — see userdirs.StateHomeForBucketDir): a bare-id locate
// with no state_dir argument must still resolve a session living in a
// sibling project bucket — the forensic scenario the doctoring diagnosis
// hit, where a sibling-bucket session was invisible to every bare-id lookup.
func TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucketA := transcripttest.NewBucketUnder(t, stateHome)
	bucketB := transcripttest.NewBucketUnder(t, stateHome)
	sidA := writeDoctorFixtureSession(t, bucketA)
	writeDoctorFixtureSession(t, bucketB)

	// The session's own state dir is bucketB — the per-project bucket shape.
	rt := doctorToolForTest(t, bucketB)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sidA,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate from bucket state dir: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); paths.TranscriptPath != want {
		t.Errorf("transcript_path = %q, want sibling-bucket path %q", paths.TranscriptPath, want)
	}
	if paths.ProjectID != filepath.Base(bucketA) {
		t.Errorf("project_id = %q, want sibling bucket dir name %q", paths.ProjectID, filepath.Base(bucketA))
	}
}

// TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript pins one coordinate
// system for both transcript readers. doctor_evener's transcript rows carry
// read_transcript's turn numbers, its range selects by them, and an entry
// read_transcript omits (here a notice) carries no turn number. A number read
// in one tool and passed to the other names the same turn.
func TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, bucket, schema.SessionMeta{ID: sid},
		schema.NewTurn(schema.TurnUserInput, llm.User("first ask")),
		schema.Turn{Kind: schema.TurnNotice, Notice: &schema.NoticeInfo{
			Kind:       schema.NoticeToolRepair,
			ToolRepair: &schema.ToolRepairNotice{ToolName: "shell", CallID: "call_shell_1", Changes: []string{"drop_unknown:timeout:dropped timeout"}},
		}},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("the reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second ask")),
	)
	transcripttest.SaveSessionSpec(t, bucket, transcripttest.SessionSpec{ID: sid, Name: "coordinates", UpdatedAt: time.Now().UTC()})

	whole, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range whole.Turns {
		number := "-"
		if row.Turn != nil {
			number = strconv.Itoa(*row.Turn)
		}
		got = append(got, number+" "+row.Text)
	}
	want := []string{"0 first ask", "- ", "1 the reply", "2 second ask"}
	if !slices.Equal(got, want) {
		t.Fatalf("doctor rows = %q, want %q", got, want)
	}
	if whole.TurnsTotal != 3 || whole.TurnsRendered != 3 || whole.Elided != 0 {
		t.Fatalf("doctor counts total/rendered/elided = %d/%d/%d, want 3/3/0", whole.TurnsTotal, whole.TurnsRendered, whole.Elided)
	}

	deps := &transcripttool.Sources{StateDir: bucket, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	for _, row := range whole.Turns {
		if row.Turn == nil {
			continue
		}
		window := fmt.Sprintf("%d-%d", *row.Turn, *row.Turn)
		narrowed, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{Range: window})
		if err != nil {
			t.Fatal(err)
		}
		if len(narrowed.Turns) == 0 || narrowed.Turns[0].Turn == nil || *narrowed.Turns[0].Turn != *row.Turn || narrowed.TurnsRendered != 1 {
			t.Fatalf("doctor range %s = %+v, want turn %d first and alone among turns", window, narrowed.Turns, *row.Turn)
		}
		var env transcriptview.MarkdownEnvelope
		readBoundTranscript(t, deps, map[string]any{"transcript_ref": "local:" + sid, "range": window}, &env)
		content := env.Content
		if !strings.Contains(content, fmt.Sprintf("## Turn %d ", *row.Turn)) || !strings.Contains(content, row.Text) {
			t.Errorf("read_transcript range %s does not show doctor's turn %d (%q):\n%s", window, *row.Turn, row.Text, content)
		}
	}
}

func TestScheduleToolManagerOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		manager bool
		want    bool
	}{
		{"ordinary", false, false},
		{"manager", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = tc.manager })
			root.SetHubClient(&managerStateForUnit{err: errors.New("no state read may gate Manager tools")})
			if got := root.reg.Get("schedule") != nil; got != tc.want {
				t.Fatalf("schedule registered = %v, want %v", got, tc.want)
			}
			var advertised bool
			for _, td := range root.ToolDefinitions() {
				advertised = advertised || td.Name == "schedule"
			}
			if advertised != tc.want {
				t.Fatalf("schedule advertised = %v, want %v", advertised, tc.want)
			}
		})
	}
}

type scheduleHubStub struct {
	requests []appwire.SessionOperationRequest
	handler  func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

func (*scheduleHubStub) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "inst-mgr", Manager: true}, nil
}

func (s *scheduleHubStub) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	s.requests = append(s.requests, req)
	return s.handler(req)
}

func (*scheduleHubStub) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("not implemented")
}

func newScheduleToolSession(t *testing.T) (*Session, *scheduleHubStub) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	stub := &scheduleHubStub{}
	root.SetHubClient(stub)
	return root, stub
}

func TestScheduleToolDispatch(t *testing.T) {
	root, stub := newScheduleToolSession(t)
	stub.handler = func(req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		resp := &appwire.ScheduleResponse{Action: req.Schedule.Action}
		switch req.Schedule.Action {
		case appwire.ScheduleActionList:
			resp.List = &appwire.ScheduleListResponse{Jobs: []appwire.ScheduleJobView{{ID: "morning"}}}
		case appwire.ScheduleActionGet:
			resp.Job = &appwire.ScheduleJobView{ID: req.Schedule.ID}
		case appwire.ScheduleActionCreate:
			resp.Job = &appwire.ScheduleJobView{ID: "sch_1", NextOccurrences: []string{"2026-12-08T00:00:00Z"}}
		case appwire.ScheduleActionUpdate:
			resp.Updated = true
		case appwire.ScheduleActionDelete:
			resp.Deleted = true
		case appwire.ScheduleActionRunNow:
			resp.Run = &appwire.ScheduleRun{RunID: "run_now_1", Status: "running"}
		case appwire.ScheduleActionRuns:
			resp.Runs = &appwire.ScheduleRunsResponse{Runs: []appwire.ScheduleRun{{RunID: "run_1"}}}
		}
		return appwire.SessionOperationResponse{Schedule: resp}, nil
	}

	calls := []struct {
		action string
		args   string
		arm    string
	}{
		{"list", `{"action":"list","intent":"Listing jobs"}`, "list"},
		{"get", `{"action":"get","id":"morning","intent":"Reading job"}`, "job"},
		{"create", `{"action":"create","job":{"name":"Morning","cron":"30 8 * * MON-FRI","timezone":"UTC","session":"sticky","cwd":"/repo","prompt":"Check","grace":"6h","max_run":"45m","keep_runs":15,"enabled":false},"intent":"Creating job"}`, "job"},
		{"update", `{"action":"update","id":"morning","job":{"cron":"@hourly","timezone":"UTC","cwd":"/repo","prompt":"Check"},"intent":"Updating job"}`, "updated"},
		{"delete", `{"action":"delete","id":"morning","intent":"Deleting job"}`, "deleted"},
		{"run_now", `{"action":"run_now","id":"morning","intent":"Running job"}`, "run"},
		{"runs", `{"action":"runs","id":"morning","limit":10,"offset":5,"intent":"Listing runs"}`, "runs"},
	}
	for i, c := range calls {
		res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: c.action, Name: "schedule", Arguments: json.RawMessage(c.args)})
		if res.IsError {
			t.Fatalf("%s failed: %s", c.action, res.Output)
		}
		if len(stub.requests) != i+1 || stub.requests[i].Schedule == nil || stub.requests[i].Schedule.Action != c.action {
			t.Fatalf("%s request = %+v", c.action, stub.requests)
		}
		if err := stub.requests[i].Validate(); err != nil {
			t.Fatalf("%s request arms: %v", c.action, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(res.Output), &decoded); err != nil {
			t.Fatalf("%s output: %v", c.action, err)
		}
		if _, ok := decoded[c.arm]; !ok {
			t.Fatalf("%s output = %s, missing %q arm", c.action, res.Output, c.arm)
		}
	}

	create := stub.requests[2].Schedule
	if create.Job == nil || create.Job.KeepRuns == nil || *create.Job.KeepRuns != 15 ||
		create.Job.MaxRun != "45m" || create.Job.Enabled == nil || *create.Job.Enabled {
		t.Fatalf("create job mapping = %+v", create.Job)
	}
	if runs := stub.requests[6].Schedule; runs.Limit != 10 || runs.Offset != 5 {
		t.Fatalf("runs paging = %+v", runs)
	}
}

func TestScheduleToolPropagatesWireRefusal(t *testing.T) {
	root, stub := newScheduleToolSession(t)
	stub.handler = func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		return appwire.SessionOperationResponse{}, appwire.TargetBusy("schedule target is busy")
	}
	res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
		ID: "busy", Name: "schedule", Arguments: json.RawMessage(`{"action":"run_now","id":"morning","intent":"Running job"}`),
	})
	var wire appwire.WireError
	if !res.IsError || !errors.As(res.Err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("res.Err = %T (%v), want CodeConflict WireError", res.Err, res.Err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy {
		t.Fatalf("wire.Data = %#v, want targetBusy", wire.Data)
	}
}

func TestScheduleToolRejectsMissingArgumentsBeforeHub(t *testing.T) {
	root, stub := newScheduleToolSession(t)
	stub.handler = func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		t.Fatal("invalid call reached the hub")
		return appwire.SessionOperationResponse{}, nil
	}
	for _, args := range []string{
		`{"action":"create","intent":"x"}`,
		`{"action":"get","intent":"x"}`,
		`{"action":"update","id":"morning","intent":"x"}`,
	} {
		res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "bad", Name: "schedule", Arguments: json.RawMessage(args)})
		if !res.IsError {
			t.Fatalf("args %s: expected error, got %+v", args, res)
		}
	}
}

func TestDetailedStatusIncludesProviderNativeWebSearch(t *testing.T) {
	profile := newAnthropicProfile("claude-sonnet-4-6")
	if !profile.SupportsWebSearch() {
		t.Fatal("pre-condition: Anthropic profile must support provider-native web search")
	}
	session := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(profile), withConfig(SessionConfig{StateDir: t.TempDir()}))
	count := 0
	for _, ti := range session.DetailedStatus().Tools {
		if ti.Name == "web_search" {
			count++
			if ti.Source != "provider" {
				t.Fatalf("web_search source = %q, want provider", ti.Source)
			}
		}
	}
	if count != 1 {
		t.Fatalf("web_search entries = %d, want 1 in %+v", count, session.DetailedStatus().Tools)
	}
}

func TestDetailedStatusOmitsProviderNativeWebSearchInCodeModeOnly(t *testing.T) {
	profile := newAnthropicProfile("claude-sonnet-4-6")
	session := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(profile), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	for _, ti := range session.DetailedStatus().Tools {
		if ti.Name == "web_search" {
			t.Fatalf("code_mode_only inventory listed provider-native web_search: %+v", session.DetailedStatus().Tools)
		}
	}
}

func TestDetailedStatusToolsOnlyListCallableTools(t *testing.T) {
	toolNames := func(ds DetailedStatus) map[string]bool {
		out := make(map[string]bool, len(ds.Tools))
		for _, ti := range ds.Tools {
			out[ti.Name] = true
		}
		return out
	}

	codeMode := newSession(t, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	got := toolNames(codeMode.DetailedStatus())
	if got["update_goal"] {
		t.Fatal("code_mode_only session without a goal listed update_goal in its tool inventory")
	}
	if !got["read_file"] {
		t.Fatal("code_mode_only session tool inventory missing read_file reachable through run_code")
	}

	codeMode.registerTool("custom_tool", "fixture", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return nil, nil
	})
	if !toolNames(codeMode.DetailedStatus())["custom_tool"] {
		t.Fatal("code_mode_only session tool inventory missing custom tool reachable through run_code")
	}

	if _, err := codeMode.SetGoal(context.Background(), "test goal"); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !toolNames(codeMode.DetailedStatus())["update_goal"] {
		t.Fatal("code_mode_only session with a goal did not list update_goal")
	}
	if err := codeMode.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	if toolNames(codeMode.DetailedStatus())["update_goal"] {
		t.Fatal("code_mode_only session after ClearGoal listed update_goal")
	}

	hybrid := newSession(t, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	mcpDef := llm.ToolDefinition{
		Name:        "demo__search",
		Description: "synthetic MCP tool",
		Parameters:  map[string]any{"type": "object"},
	}
	hybrid.mu.Lock()
	if err := hybrid.reg.Register(tool.RegisteredTool{
		Definition: mcpDef,
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		hybrid.mu.Unlock()
		t.Fatalf("register MCP tool: %v", err)
	}
	hybrid.mcp.SetToolDefinitions(append(hybrid.mcp.ToolDefinitions(), mcpDef))
	hybrid.rebuildToolDefsCache()
	hybrid.mu.Unlock()
	if !toolNames(hybrid.DetailedStatus())["demo__search"] {
		t.Fatal("hybrid session tool inventory dropped MCP tool callable through run_code")
	}
}

func TestS3Cov_ToolDefinitions(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	defs := s.ToolDefinitions()
	if len(defs) == 0 {
		t.Fatal("expected some advertised tool definitions")
	}
	// The returned slice must be a copy — mutating it must not affect the cache.
	defs[0] = llm.ToolDefinition{Name: "clobbered"}
	again := s.ToolDefinitions()
	if again[0].Name == "clobbered" {
		t.Fatal("ToolDefinitions must return a defensive copy")
	}
}

// TestS3Cov_DetailedStatus_MCPBranch drives DetailedStatus with a real in-memory
// MCP manager attached, so the tool-categorization arm that labels a tool
// "mcp:<server>" (and populates ds.MCP) is exercised.
func TestS3Cov_DetailedStatus_MCPBranch(t *testing.T) {
	t.Parallel()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "ext", Version: "1.0.0"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "greet",
		Description: "greets",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "hi"}}}, nil
	})

	st, ct := mcpsdk.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	mgr, err := mcp.NewManager(ctx, []mcpconfig.ServerConfig{{Name: "ext", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){
			func(context.Context) (mcpsdk.Transport, error) { return ct, nil },
		})
	if err != nil {
		t.Fatalf("mcp.NewManager: %v", err)
	}

	sess := newSession(t)
	if err := mgr.RegisterTools(sess.reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	sess.mcp.SetManager(mgr)
	sess.mu.Lock()
	sess.rebuildToolDefsCache()
	sess.mu.Unlock()

	ds := sess.DetailedStatus()
	if len(ds.MCP) == 0 {
		t.Fatal("expected MCP servers in DetailedStatus")
	}
	var found bool
	for _, ti := range ds.Tools {
		if ti.Name == "ext__greet" {
			found = true
			if ti.Source != "mcp:ext" {
				t.Fatalf("ext__greet source = %q, want mcp:ext", ti.Source)
			}
		}
	}
	if !found {
		t.Fatalf("ext__greet tool not categorized in DetailedStatus: %+v", ds.Tools)
	}
}

func TestS5Cov_ToolDefinitionHelpers(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{
		{Name: "a", Description: "does a"},
		{Name: "b"}, // no description
		{Name: "a"}, // duplicate
		{Name: ""},  // empty
	}
	names := toolNamesFromDefinitions(defs)
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("toolNamesFromDefinitions = %v, want [a b] (deduped, empty dropped)", names)
	}
	set := toolNameSetFromDefinitions(defs)
	if !set["a"] || !set["b"] || set[""] {
		t.Errorf("toolNameSetFromDefinitions = %v", set)
	}
}
