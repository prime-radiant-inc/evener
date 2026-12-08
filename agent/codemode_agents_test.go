package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/goleak"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func requestContainsUserMarker(req llm.Request, marker string) bool {
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleUser && strings.Contains(msg.Text(), marker) {
			return true
		}
	}
	return false
}

func requestHasTool(req llm.Request, name string) bool {
	for _, td := range req.Tools {
		if td.Name == name {
			return true
		}
	}
	return false
}

// TestCodeModeAgentsE2E_Depth2RecursiveRLM exercises a full depth-2 recursive
// RLM flow over real compiled `evener _code-worker` subprocesses inside Linux
// bwrap:
//
//	root run_code -> await agents.run({prompt, schema})
//	  -> child receives run_code -> child calls run_code -> await llm.query
//	  -> child calls communicate(send_and_continue) [progress update]
//	  -> child calls communicate(send_and_end_turn, output={...})
//	-> root JS receives structured result.data directly and computes 42,
//	   with ZERO leaked parent L1 wakes even after flushPendingDelegateDeliveries.
func TestCodeModeAgentsE2E_Depth2RecursiveRLM(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	rootJS := `
const childRes = await agents.run({
  prompt: "RLM_DEPTH2_CHILD: compute structured value via run_code",
  schema: {
    type: "object",
    properties: {
      computed: { type: "integer" },
      tag: { type: "string" },
    },
    required: ["computed", "tag"],
    additionalProperties: false,
  },
  intent: "Delegating depth-2 recursive RLM step",
});
return {
  status: childRes.status,
  valid: childRes.structured_valid,
  doubled: childRes.data.computed * 2,
  tag: childRes.data.tag,
};
`

	childJS := `
const sub = await llm.query("RLM_SUBLM_QUERY: compute base", {
  schema: {
    type: "object",
    properties: {
      base: { type: "integer" },
      tag: { type: "string" },
    },
    required: ["base", "tag"],
    additionalProperties: false,
  },
  intent: "Querying sub-LM inside child run_code",
});
return { computed: sub.base + 1, tag: sub.tag };
`

	var rootRound atomic.Int32
	var childRound atomic.Int32
	var childSawRunCode atomic.Bool
	var childSubLMCount atomic.Int32
	var rootToolOutputMu sync.Mutex
	var rootToolOutput string
	var rootToolErr bool

	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			// Single-shot sub-LM invoked from the child's run_code cell.
			if req.RequireNoTools {
				childSubLMCount.Add(1)
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"base":20,"tag":"rlm-depth2"}`),
					Usage:    llm.Usage{InputTokens: 15, OutputTokens: 8, TotalTokens: 23},
				}, nil
			}

			// Child delegate requests carry the child prompt marker.
			if requestContainsUserMarker(req, "RLM_DEPTH2_CHILD") {
				r := childRound.Add(1)
				switch r {
				case 1:
					if requestHasTool(req, "run_code") {
						childSawRunCode.Store(true)
					}
					return agenttest.ToolCallResponse(makeRunCodeToolCall("child_rc_1", childJS, "Running child code cell")), nil
				case 2:
					// Emit a mid-work progress update via communicate(send_and_continue).
					out, isErr := extractToolResultContent(req, "child_rc_1")
					if isErr || !strings.Contains(out, `"computed":21`) {
						t.Errorf("child run_code output = (isErr=%v, %q), want computed:21", isErr, out)
					}
					return updateResponse("child_upd_1", "depth2-progress-checkpoint"), nil
				default:
					return communicateOutputResponse("child_done_1", "depth2-finished", map[string]any{
						"computed": 21,
						"tag":      "rlm-depth2",
					}), nil
				}
			}

			// Root session rounds.
			if rootRound.Add(1) == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("root_rc_1", rootJS, "Running root depth-2 RLM cell")), nil
			}
			out, isErr := extractToolResultContent(req, "root_rc_1")
			rootToolOutputMu.Lock()
			rootToolOutput = out
			rootToolErr = isErr
			rootToolOutputMu.Unlock()
			return agenttest.FinalResponse("depth2-complete"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	var wakeMu sync.Mutex
	parentWakes := 0
	root.SetNotifyFunc(func() {
		wakeMu.Lock()
		parentWakes++
		wakeMu.Unlock()
	})

	seenEvents, stopCapture := captureEvents(root)
	t.Cleanup(stopCapture)

	reply, err := root.ProcessInput(tripwireCtx(t), "run depth-2 RLM", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if reply != "depth2-complete" {
		t.Fatalf("reply = %q, want depth2-complete", reply)
	}
	stopCapture()

	if !childSawRunCode.Load() {
		t.Fatal("depth-2 child did not receive run_code in advertised tools")
	}
	if childSubLMCount.Load() != 1 {
		t.Fatalf("child llm.query calls = %d, want 1", childSubLMCount.Load())
	}

	rootToolOutputMu.Lock()
	gotOut, gotErr := rootToolOutput, rootToolErr
	rootToolOutputMu.Unlock()
	if gotErr {
		t.Fatalf("root run_code returned error: %s", gotOut)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(gotOut), "\n")
	var parsed struct {
		Status  string `json:"status"`
		Valid   bool   `json:"valid"`
		Doubled int    `json:"doubled"`
		Tag     string `json:"tag"`
	}
	if err := json.Unmarshal([]byte(firstLine), &parsed); err != nil {
		t.Fatalf("decode root run_code output %q: %v", gotOut, err)
	}
	if parsed.Status != "completed" || !parsed.Valid || parsed.Doubled != 42 || parsed.Tag != "rlm-depth2" {
		t.Fatalf("root received unexpected structured RLM result: %+v", parsed)
	}

	// Verify progress activity arrived on root without any L1 wake.
	sawAgentProgress := false
	for _, ev := range *seenEvents {
		if d, ok := ev.Data.(events.CodeCallActivityData); ok && d.Kind == "agent" && d.Status == "progress" {
			sawAgentProgress = true
			break
		}
	}
	if !sawAgentProgress {
		t.Fatal("expected EventCodeCallActivity kind=agent status=progress from child communicate(send_and_continue)")
	}

	if err := root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flushPendingDelegateDeliveries: %v", err)
	}
	wakeMu.Lock()
	wakes := parentWakes
	wakeMu.Unlock()
	if wakes != 0 {
		t.Fatalf("parent L1 wakes = %d, want 0 for InlineOnly depth-2 child", wakes)
	}

	// Verify persisted Turn.CodeCalls records the child agent call as completed.
	sessID := root.ID()
	root.Close()
	td, err := readTranscriptFull(context.Background(), transcriptPath(stateDir, sessID), "")
	if err != nil {
		t.Fatalf("readTranscriptFull: %v", err)
	}
	var agentRecords []schema.CodeAgentCallRecord
	for _, entry := range td.Entries {
		for _, cc := range entry.Turn.CodeCalls {
			agentRecords = append(agentRecords, cc.AgentCalls...)
		}
	}
	if len(agentRecords) != 1 || agentRecords[0].Status != "completed" {
		t.Fatalf("Turn.CodeCalls.AgentCalls = %+v, want 1 completed record", agentRecords)
	}
}

// TestCodeModeAgentsE2E_DirectVsNestedReadOnlyParityAndMCPPreserved verifies
// that for the exact same read-only sandboxed session with a configured MCP
// server, direct tool calls and nested run_code (tools.*) calls behave
// identically: protected workspace bytes remain unchanged under write_file,
// edit_file, and run_shell_command; permitted writes inside $EVENER_SCRATCH_DIR
// succeed; and configured MCP tools remain preserved and callable.
func TestCodeModeAgentsE2E_DirectVsNestedReadOnlyParityAndMCPPreserved(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)

	wsDir := t.TempDir()
	stateDir := t.TempDir()
	protectedPath := filepath.Join(wsDir, "protected.txt")
	const initialBytes = "immutable-workspace-bytes\n"
	if err := os.WriteFile(protectedPath, []byte(initialBytes), 0o600); err != nil {
		t.Fatalf("write protected.txt: %v", err)
	}

	// Set up an in-memory MCP server with a deterministic echo tool.
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "parity-mcp", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "echo",
		Description: "Echoes the supplied value",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"value": map[string]any{"type": "string"},
			},
			"required": []string{"value"},
		},
	}, func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		var args struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echo:" + args.Value}},
		}, nil
	})
	st, ct := mcpsdk.NewInMemoryTransports()
	if _, err := server.Connect(tripwireCtx(t), st, nil); err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	mgr, outcomes := mcp.NewManager(tripwireCtx(t), []mcpconfig.ServerConfig{
		{Name: "ext", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){
		func(context.Context) (mcpsdk.Transport, error) { return ct, nil },
	})
	if len(outcomes) != 0 {
		t.Fatalf("mcp.NewManager outcomes = %+v", outcomes)
	}

	// Build a LocalExecutionEnvironment with a real read-only sandbox + real scratch dir.
	env := execenv.NewLocalExecutionEnvironment(wsDir)
	facts := sandbox.RealProber{}.Probe()
	netOff := false
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly, Network: &netOff}, facts, wsDir)
	if err != nil {
		t.Skipf("real read-only sandbox unavailable on this host: %v", err)
	}
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox(ModeReadOnly): %v", err)
	}
	t.Cleanup(env.DisposeSandboxScratch)
	scratchDir := env.SessionScratchDir()
	if scratchDir == "" {
		t.Fatal("EnableSandbox(ModeReadOnly) provisioned empty ScratchDir")
	}

	c := llm.NewClient()
	c.Register(&codeModeCallbackAdapter{
		provider: "openai",
		handle: func(context.Context, llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("ok"), nil
		},
	})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	if err := mgr.RegisterTools(sess.reg); err != nil {
		t.Fatalf("RegisterTools(mcp): %v", err)
	}
	sess.mcpMgr = mgr
	sess.mcpTools = mgr.ToolDefinitions()
	sess.rebuildToolDefsCache()

	ctx := tripwireCtx(t)

	// 1. DIRECT arm: workspace mutations refused, scratch write succeeds, MCP works.
	directWriteArgs, _ := json.Marshal(map[string]any{"file_path": protectedPath, "content": "direct-clobber", "intent": "Attempting direct write"})
	if res := sess.execTool(ctx, llm.ToolCallData{ID: "d_write", Name: "write_file", Type: "function", Arguments: directWriteArgs}, ""); !res.IsError {
		t.Fatalf("direct write_file on read-only workspace succeeded: %+v", res)
	}
	directEditArgs, _ := json.Marshal(map[string]any{
		"file_path": protectedPath,
		"edits":     []map[string]any{{"old_string": "immutable", "new_string": "mutated"}},
		"intent":    "Attempting direct edit",
	})
	if res := sess.execTool(ctx, llm.ToolCallData{ID: "d_edit", Name: "edit_file", Type: "function", Arguments: directEditArgs}, ""); !res.IsError {
		t.Fatalf("direct edit_file on read-only workspace succeeded: %+v", res)
	}
	directShellArgs, _ := json.Marshal(map[string]any{
		"command": fmt.Sprintf("printf 'shell-clobber' > %q", protectedPath),
		"intent":  "Attempting direct shell write",
	})
	directShellRes := sess.execTool(ctx, llm.ToolCallData{ID: "d_shell", Name: "run_shell_command", Type: "function", Arguments: directShellArgs}, "")
	if b, _ := os.ReadFile(protectedPath); string(b) != initialBytes {
		t.Fatalf("direct shell modified protected workspace file (res=%+v): got %q", directShellRes, string(b))
	}

	directScratch := filepath.Join(scratchDir, "direct.txt")
	directScratchArgs, _ := json.Marshal(map[string]any{"file_path": directScratch, "content": "direct-scratch-ok", "intent": "Writing direct scratch"})
	if res := sess.execTool(ctx, llm.ToolCallData{ID: "d_scratch", Name: "write_file", Type: "function", Arguments: directScratchArgs}, ""); res.IsError {
		t.Fatalf("direct scratch write_file failed: %s", res.Output)
	}
	if b, err := os.ReadFile(directScratch); err != nil || string(b) != "direct-scratch-ok" {
		t.Fatalf("direct scratch file = (%q, %v), want direct-scratch-ok", string(b), err)
	}

	directMCPArgs, _ := json.Marshal(map[string]any{"value": "direct"})
	directMCPRes := sess.execTool(ctx, llm.ToolCallData{ID: "d_mcp", Name: "ext__echo", Type: "function", Arguments: directMCPArgs}, "")
	if directMCPRes.IsError || !strings.Contains(directMCPRes.Output, "echo:direct") {
		t.Fatalf("direct MCP call = (isErr=%v, out=%q), want echo:direct", directMCPRes.IsError, directMCPRes.Output)
	}

	// 2. NESTED arm (real QuickJS inside real bwrap via run_code): exact same parity!
	nestedScratch := filepath.Join(scratchDir, "nested.txt")
	nestedJS := fmt.Sprintf(`
const protectedPath = %q;
const scratchPath = %q;

let writeDenied = false;
try {
  await tools.write_file({ file_path: protectedPath, content: "nested-clobber", intent: "Nested write attempt" });
} catch (_) { writeDenied = true; }

let editDenied = false;
try {
  await tools.edit_file({
    file_path: protectedPath,
    edits: [{ old_string: "immutable", new_string: "mutated" }],
    intent: "Nested edit attempt",
  });
} catch (_) { editDenied = true; }

let shellFailed = false;
try {
  const sh = await tools.run_shell_command({
    command: "printf 'nested-shell-clobber' > " + JSON.stringify(protectedPath),
    intent: "Nested shell write attempt",
  });
  shellFailed = sh.exit_code !== 0;
} catch (_) { shellFailed = true; }

await tools.write_file({ file_path: scratchPath, content: "nested-scratch-ok", intent: "Nested scratch write" });
const mcpRes = await tools.ext__echo({ value: "nested" });
const mcpText = typeof mcpRes === "string" ? mcpRes : (mcpRes && mcpRes.text ? mcpRes.text : JSON.stringify(mcpRes));

return {
  write_denied: writeDenied,
  edit_denied: editDenied,
  shell_failed: shellFailed,
  mcp_text: mcpText,
};
`, protectedPath, nestedScratch)

	nestedRes := sess.execTool(ctx, makeRunCodeToolCall("rc_parity_1", nestedJS, "Checking direct-vs-nested read-only parity"), "")
	if nestedRes.IsError {
		t.Fatalf("nested run_code parity cell failed: %s", nestedRes.Output)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(nestedRes.Output), "\n")
	var parity struct {
		WriteDenied bool   `json:"write_denied"`
		EditDenied  bool   `json:"edit_denied"`
		ShellFailed bool   `json:"shell_failed"`
		MCPText     string `json:"mcp_text"`
	}
	if err := json.Unmarshal([]byte(firstLine), &parity); err != nil {
		t.Fatalf("decode nested parity output %q: %v", nestedRes.Output, err)
	}
	if !parity.WriteDenied || !parity.EditDenied {
		t.Fatalf("nested read-only write/edit not denied: %+v", parity)
	}
	if env.Wrapper != nil && !parity.ShellFailed {
		t.Fatalf("nested read-only shell unexpectedly exited 0 under enforcing bwrap: %+v", parity)
	}
	if !strings.Contains(parity.MCPText, "echo:nested") {
		t.Fatalf("nested MCP tool output = %q, want echo:nested", parity.MCPText)
	}
	if b, err := os.ReadFile(protectedPath); err != nil || string(b) != initialBytes {
		t.Fatalf("protected workspace bytes changed after direct+nested attempts: (%q, %v)", string(b), err)
	}
	if b, err := os.ReadFile(nestedScratch); err != nil || string(b) != "nested-scratch-ok" {
		t.Fatalf("nested scratch file = (%q, %v), want nested-scratch-ok", string(b), err)
	}
}

// TestCodeModeAgentsE2E_HubOnlyManagerRefusesAgentsRunIdentically verifies that
// a hub-only Manager refuses agents.run invoked from real QuickJS inside bwrap
// identically to direct delegate, spawning zero child delegates.
func TestCodeModeAgentsE2E_HubOnlyManagerRefusesAgentsRunIdentically(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(&codeModeCallbackAdapter{
		provider: "openai",
		handle: func(context.Context, llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("ok"), nil
		},
	})
	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		Manager:           true,
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	root.mu.Lock()
	root.profile = &provider.Profile{}
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	if root.hubOrdinaryAvailable("delegate") {
		t.Fatal("fixture error: expected hub-only Manager with ordinary delegate unavailable")
	}

	ctx := tripwireCtx(t)

	// Direct delegate without hub must be refused.
	directArgs, _ := json.Marshal(map[string]any{"prompt": "direct manager probe"})
	directRes := root.dispatchToolCall(ctx, llm.ToolCallData{
		ID:        "mgr_direct_1",
		Name:      "delegate",
		Type:      "function",
		Arguments: directArgs,
	}, false)
	if !directRes.IsError {
		t.Fatalf("direct delegate on hub-only Manager succeeded unexpectedly: %+v", directRes)
	}

	// Real QuickJS run_code calling agents.run must also be refused.
	jsCode := `
let refused = false;
try {
  await agents.run({ prompt: "inline manager probe" });
} catch (e) {
  refused = true;
}
return { refused };
`
	rcRes := root.execTool(ctx, makeRunCodeToolCall("mgr_rc_1", jsCode, "Checking hub-only Manager agents.run refusal"), "")
	if rcRes.IsError {
		t.Fatalf("run_code wrapper failed: %s", rcRes.Output)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(rcRes.Output), "\n")
	var out struct {
		Refused bool `json:"refused"`
	}
	if err := json.Unmarshal([]byte(firstLine), &out); err != nil || !out.Refused {
		t.Fatalf("hub-only Manager agents.run result = %q, want refused=true", rcRes.Output)
	}
	if snap := root.delegateController.Snapshot(); len(snap.rows) != 0 {
		t.Fatalf("hub-only Manager spawned %d delegates, want 0", len(snap.rows))
	}
}

// TestCodeModeAgentsE2E_ParallelSpawnTeardownAndDelegateSendHygiene exercises
// parallel agents.spawn + Promise.all, aborted-cell TeardownCell with an
// in-flight blocking child, and nested tools.delegate_send error teardown over
// real bwrap workers.
func TestCodeModeAgentsE2E_ParallelSpawnTeardownAndDelegateSendHygiene(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)

	t.Run("parallel_spawn_and_promise_all_completes_cleanly", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		stateDir := t.TempDir()

		jsCode := `
const h1 = await agents.spawn({ prompt: "PAR_CHILD_1: task one", intent: "Spawning worker 1" });
const h2 = await agents.spawn({ prompt: "PAR_CHILD_2: task two", intent: "Spawning worker 2" });
const [r1, r2] = await Promise.all([h1.wait(), h2.wait()]);
return { ids: [h1.id, h2.id], statuses: [r1.status, r2.status], texts: [r1.text, r2.text] };
`
		var rootRound atomic.Int32
		var toolOut string
		var toolErr bool
		var mu sync.Mutex

		adapter := &codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				if requestContainsUserMarker(req, "PAR_CHILD_1") {
					return agenttest.FinalResponse("child-one-ok"), nil
				}
				if requestContainsUserMarker(req, "PAR_CHILD_2") {
					return agenttest.FinalResponse("child-two-ok"), nil
				}
				if rootRound.Add(1) == 1 {
					return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_par_spawn", jsCode, "Running parallel agents.spawn")), nil
				}
				out, isErr := extractToolResultContent(req, "rc_par_spawn")
				mu.Lock()
				toolOut, toolErr = out, isErr
				mu.Unlock()
				return agenttest.FinalResponse("par-done"), nil
			},
		}

		c := llm.NewClient()
		c.Register(adapter)
		root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
			StateDir:          stateDir,
			CodeMode:          true,
			TurnEndsProcess:   true,
			MaxSubagentDepth:  2,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(root.Close)

		var wakes atomic.Int32
		root.SetNotifyFunc(func() { wakes.Add(1) })

		if _, err := root.ProcessInput(tripwireCtx(t), "parallel spawn", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if toolErr {
			t.Fatalf("parallel spawn run_code failed: %s", toolOut)
		}
		firstLine, _, _ := strings.Cut(strings.TrimSpace(toolOut), "\n")
		var res struct {
			Statuses []string `json:"statuses"`
			Texts    []string `json:"texts"`
		}
		if err := json.Unmarshal([]byte(firstLine), &res); err != nil {
			t.Fatalf("decode output %q: %v", toolOut, err)
		}
		if !slices.Equal(res.Statuses, []string{"completed", "completed"}) {
			t.Fatalf("statuses = %v, want [completed completed]", res.Statuses)
		}
		if !slices.Equal(res.Texts, []string{"child-one-ok", "child-two-ok"}) {
			t.Fatalf("texts = %v, want [child-one-ok child-two-ok]", res.Texts)
		}
		if err := root.flushPendingDelegateDeliveries(); err != nil {
			t.Fatalf("flushPendingDelegateDeliveries: %v", err)
		}
		if wakes.Load() != 0 {
			t.Fatalf("parent L1 wakes = %d, want 0", wakes.Load())
		}
	})

	t.Run("aborted_cell_teardown_stops_blocking_spawn_without_deadlock_or_orphans", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		stateDir := t.TempDir()

		childStarted := make(chan struct{})
		var startOnce sync.Once

		jsCode := `
const hFast = await agents.spawn({ prompt: "ABORT_FAST_CHILD: quick", intent: "Spawning fast child" });
const hSlow = await agents.spawn({ prompt: "ABORT_SLOW_CHILD: wait forever", intent: "Spawning blocking child" });
await hFast.wait();
throw new Error("abort-cell-sentinel");
`
		var rootRound atomic.Int32
		adapter := &codeModeCallbackAdapter{
			provider: "openai",
			handle: func(ctx context.Context, req llm.Request) (llm.Response, error) {
				if requestContainsUserMarker(req, "ABORT_FAST_CHILD") {
					return agenttest.FinalResponse("fast-done"), nil
				}
				if requestContainsUserMarker(req, "ABORT_SLOW_CHILD") {
					startOnce.Do(func() { close(childStarted) })
					<-ctx.Done()
					return llm.Response{}, ctx.Err()
				}
				if rootRound.Add(1) == 1 {
					return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_abort_1", jsCode, "Spawning then aborting cell")), nil
				}
				return agenttest.FinalResponse("recovered"), nil
			},
		}

		c := llm.NewClient()
		c.Register(adapter)
		root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
			StateDir:          stateDir,
			CodeMode:          true,
			TurnEndsProcess:   true,
			MaxSubagentDepth:  2,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(root.Close)

		if _, err := root.ProcessInput(tripwireCtx(t), "abort spawn test", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		// No child may remain running after TeardownCell completed.
		snap := root.delegateController.Snapshot()
		if len(snap.rows) != 2 {
			t.Fatalf("delegate count = %d, want 2", len(snap.rows))
		}
		for _, row := range snap.rows {
			if row.currentRunOpen {
				t.Fatalf("orphaned running delegate after TeardownCell: %+v", row)
			}
		}
		// Zero uncompleted delivery commits may remain queued on the session.
		root.delegateDeliveryMu.Lock()
		queuedCommits := len(root.delegateDeliveryCommits)
		root.delegateDeliveryMu.Unlock()
		if queuedCommits != 0 {
			t.Fatalf("stranded delegateDeliveryCommits = %d, want 0", queuedCommits)
		}
	})

	t.Run("nested_delegate_send_leaves_zero_stranded_commits", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		stateDir := t.TempDir()

		var childCalls atomic.Int32
		var rootRound atomic.Int32
		var dlgID string
		var dlgMu sync.Mutex

		adapter := &codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				if !requestContainsUserMarker(req, "test delegate_send hygiene") && requestContainsUserMarker(req, "PERSIST_SEND_CHILD") {
					n := childCalls.Add(1)
					return agenttest.FinalResponse(fmt.Sprintf("child-reply-%d", n)), nil
				}
				r := rootRound.Add(1)
				switch r {
				case 1:
					// Launch an ordinary persistent delegate first.
					raw, _ := json.Marshal(map[string]any{
						"prompt": "PERSIST_SEND_CHILD: ready",
						"intent": "Launching ordinary delegate",
					})
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "launch_ord_1",
						Name:      "delegate",
						Type:      "function",
						Arguments: raw,
					}), nil
				case 2:
					out, _ := extractToolResultContent(req, "launch_ord_1")
					var launched struct {
						DelegateID string `json:"delegate_id"`
					}
					_ = json.Unmarshal([]byte(out), &launched)
					dlgMu.Lock()
					dlgID = launched.DelegateID
					dlgMu.Unlock()
					jsCode := fmt.Sprintf(`
const reply = await tools.delegate_send({
  to: %q,
  message: "nested follow-up",
  max_wait_ms: 5000,
  intent: "Sending follow-up from code cell",
});
throw new Error("post-send-cell-failure");
`, launched.DelegateID)
					return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_send_fail", jsCode, "Calling tools.delegate_send then throwing")), nil
				default:
					return agenttest.FinalResponse("delegate-send-checked"), nil
				}
			},
		}

		c := llm.NewClient()
		c.Register(adapter)
		root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
			StateDir:          stateDir,
			CodeMode:          true,
			TurnEndsProcess:   true,
			MaxSubagentDepth:  2,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(root.Close)

		if _, err := root.ProcessInput(tripwireCtx(t), "test delegate_send hygiene", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		dlgMu.Lock()
		gotID := dlgID
		dlgMu.Unlock()
		if gotID == "" {
			t.Fatal("ordinary delegate did not return delegate_id")
		}

		// Every commit queued under outerCallID must have been consumed cleanly
		// by appendToolResults (zero stranded commits in root.delegateDeliveryCommits).
		root.delegateDeliveryMu.Lock()
		stranded := len(root.delegateDeliveryCommits)
		root.delegateDeliveryMu.Unlock()
		if stranded != 0 {
			t.Fatalf("stranded delegateDeliveryCommits after failed cell = %d, want 0", stranded)
		}
	})
}

// TestCodeModeAgentsE2E_ZeroGoroutineLeakOnSpawnAndTeardown verifies with
// goleak that running real bwrap _code-worker cells with parallel agents.spawn,
// Promise.all, and Session.Close leaks zero goroutines.
//
// Not parallel: goleak.IgnoreCurrent() baselines live goroutines before the
// session starts and must not observe unrelated sibling parallel tests.
func TestCodeModeAgentsE2E_ZeroGoroutineLeakOnSpawnAndTeardown(t *testing.T) {
	bin := realCodeModeEvenerBinary(t)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	wsDir := t.TempDir()
	stateDir := t.TempDir()
	jsCode := `
const h1 = await agents.spawn({ prompt: "LEAK_CHILD_1: hi", intent: "Spawning child 1" });
const h2 = await agents.spawn({ prompt: "LEAK_CHILD_2: hi", intent: "Spawning child 2" });
const [r1, r2] = await Promise.all([h1.wait(), h2.wait()]);
return { a: r1.status, b: r2.status };
`
	var rootRound atomic.Int32
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			if requestContainsUserMarker(req, "LEAK_CHILD_") {
				return agenttest.FinalResponse("ok"), nil
			}
			if rootRound.Add(1) == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_goleak_1", jsCode, "Running goleak check cell")), nil
			}
			return agenttest.FinalResponse("clean"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := root.ProcessInput(tripwireCtx(t), "goleak check", nil); err != nil {
		root.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	root.Close()
}

func TestCodeModeAgentsE2E_DelegationAllowanceAndAgentsSend(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	jsCode := `
const first = await agents.run({
  agent_type: "subagent",
  delegation_allowance: 0,
  prompt: "SDD_IMPL_TASK: implement feature X",
  intent: "Running leaf implementer",
});
const second = await agents.send(first.delegate_id, "SDD_FIX_ROUND_1: fix finding A", {
  intent: "Sending fix round 1 to warm implementer",
  phase: "fix-round-1",
});
const third = await agents.send(first.delegate_id, "SDD_FIX_ROUND_2: fix finding B", {
  intent: "Sending fix round 2 to warm implementer",
  phase: "fix-round-2",
});
return {
  id1: first.delegate_id,
  id2: second.delegate_id,
  id3: third.delegate_id,
  text1: first.text,
  text2: second.text,
  text3: third.text,
  data2: second.data,
  valid2: second.structured_valid,
  status3: third.status,
};
`
	var childTurn atomic.Int32
	var childHadDelegateTool atomic.Bool
	var childSawHistoryOnRound2 atomic.Bool
	var rootRound atomic.Int32
	var toolOutMu sync.Mutex
	var toolOut string
	var toolErr bool

	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			if requestContainsUserMarker(req, "SDD_IMPL_TASK") {
				n := childTurn.Add(1)
				for _, td := range req.Tools {
					if td.Name == "delegate" {
						childHadDelegateTool.Store(true)
					}
				}
				if n == 1 {
					return agenttest.FinalResponse("implemented-v1"), nil
				}
				if n == 2 {
					if requestContainsUserMarker(req, "SDD_FIX_ROUND_1") {
						childSawHistoryOnRound2.Store(true)
					}
					rawOut, _ := json.Marshal(map[string]any{
						"message": "fixed-round-1",
						"output": map[string]any{
							"message": "fixed-round-1",
							"data":    map[string]any{"round": 1, "unwrapped": true},
						},
					})
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "comm_round2",
						Name:      "communicate",
						Type:      "function",
						Arguments: rawOut,
					}), nil
				}
				return agenttest.FinalResponse("fixed-round-2"), nil
			}
			if rootRound.Add(1) == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_sdd_send", jsCode, "Running leaf implementer and resuming via agents.send")), nil
			}
			out, isErr := extractToolResultContent(req, "rc_sdd_send")
			toolOutMu.Lock()
			toolOut, toolErr = out, isErr
			toolOutMu.Unlock()
			return agenttest.FinalResponse("sdd-complete"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	if _, err := root.ProcessInput(tripwireCtx(t), "run sdd send e2e", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if childHadDelegateTool.Load() {
		t.Fatal("leaf implementer with delegation_allowance=0 unexpectedly received delegate tool")
	}
	if childTurn.Load() != 3 || !childSawHistoryOnRound2.Load() {
		t.Fatalf("child turns=%d sawHistoryOnRound2=%v, want 3 and true", childTurn.Load(), childSawHistoryOnRound2.Load())
	}
	toolOutMu.Lock()
	gotOut, gotErr := toolOut, toolErr
	toolOutMu.Unlock()
	if gotErr || !strings.Contains(gotOut, "implemented-v1") || !strings.Contains(gotOut, "fixed-round-1") || !strings.Contains(gotOut, "fixed-round-2") {
		t.Fatalf("unexpected rc_sdd_send output (isErr=%v):\n%s", gotErr, gotOut)
	}
	if !strings.Contains(gotOut, `"unwrapped":true`) || !strings.Contains(gotOut, `"valid2":true`) || strings.Contains(gotOut, `"data2":{"message"`) {
		t.Fatalf("expected agents.send to unwrap default_envelope into data2 and mark valid2=true:\n%s", gotOut)
	}
	root.delegateDeliveryMu.Lock()
	stranded := len(root.delegateDeliveryCommits)
	root.delegateDeliveryMu.Unlock()
	if stranded != 0 {
		t.Fatalf("stranded delegateDeliveryCommits = %d, want 0", stranded)
	}
}

func TestCodeModeAgentsE2E_NestedSubBudget(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	jsCode := `
const capped = await agents.run({
  agent_type: "explorer",
  delegation_allowance: 0,
  prompt: "CAPPED_CHILD_TASK",
  budget: { max_tokens: 5 },
  intent: "Run tightly budgeted explorer",
});
const sibling = await agents.run({
  agent_type: "explorer",
  delegation_allowance: 0,
  prompt: "HEALTHY_SIBLING_TASK",
  intent: "Run normal sibling explorer after capped child",
});
return { cappedStatus: capped.status, siblingStatus: sibling.status, siblingText: sibling.text };
`

	var (
		rootRound atomic.Int32
		toolOutMu sync.Mutex
		toolOut   string
		toolErr   bool
	)
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			if requestContainsUserMarker(req, "CAPPED_CHILD_TASK") {
				return agenttest.FinalResponse("should-not-run"), nil
			}
			if requestContainsUserMarker(req, "HEALTHY_SIBLING_TASK") {
				return agenttest.FinalResponse("sibling-ok"), nil
			}
			if rootRound.Add(1) == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_subbudget", jsCode, "Testing nested child budget cap")), nil
			}
			out, isErr := extractToolResultContent(req, "rc_subbudget")
			toolOutMu.Lock()
			toolOut, toolErr = out, isErr
			toolOutMu.Unlock()
			return agenttest.FinalResponse("subbudget-done"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	if _, err := root.ProcessInput(tripwireCtx(t), "run nested sub-budget e2e", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	toolOutMu.Lock()
	gotOut, gotErr := toolOut, toolErr
	toolOutMu.Unlock()
	if gotErr {
		t.Fatalf("rc_subbudget returned error:\n%s", gotOut)
	}
	if !strings.Contains(gotOut, `"cappedStatus":"failed"`) {
		t.Fatalf("expected tightly capped child to fail on token budget, got:\n%s", gotOut)
	}
	if !strings.Contains(gotOut, `"siblingStatus":"completed"`) || !strings.Contains(gotOut, "sibling-ok") {
		t.Fatalf("expected sibling after capped child to succeed under intact parent budget, got:\n%s", gotOut)
	}
	// Both launched runs must be accounted for in RootCodeBudget.AgentRunsUsed.
	if snap := root.rootCodeBudget.Snapshot(); snap.AgentRunsUsed != 2 {
		t.Fatalf("root AgentRunsUsed = %d, want 2", snap.AgentRunsUsed)
	}

	// Verify max_agent_runs cap is actually enforced by ReserveAgentRun on delegate launch.
	rootTight, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          t.TempDir(),
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		rootCodeBudget:    codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxAgentRuns: 1}),
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession rootTight: %v", err)
	}
	t.Cleanup(rootTight.Close)
	h1, err := rootTight.runInlineDelegateWithOuterCtx(tripwireCtx(t), tripwireCtx(t), "outer-cap-1", "cell-cap", inlineDelegateArgs{
		Prompt:    "HEALTHY_SIBLING_TASK",
		AgentType: "explorer",
	})
	if err != nil {
		t.Fatalf("first inline delegate under MaxAgentRuns=1 failed: %v", err)
	}
	t.Cleanup(func() { _, _ = rootTight.codeAgents.Stop(context.Background(), h1.DelegateID) })
	_, err2 := rootTight.runInlineDelegateWithOuterCtx(tripwireCtx(t), tripwireCtx(t), "outer-cap-2", "cell-cap", inlineDelegateArgs{
		Prompt:    "HEALTHY_SIBLING_TASK",
		AgentType: "explorer",
	})
	if !errors.Is(err2, codemode.ErrBudgetAgentRunsExceeded) {
		t.Fatalf("second inline delegate under MaxAgentRuns=1 err = %v, want ErrBudgetAgentRunsExceeded", err2)
	}
	if snap := rootTight.rootCodeBudget.Snapshot(); snap.AgentRunsUsed != 1 || snap.AgentRunsRemaining != 0 {
		t.Fatalf("rootTight AgentRuns snapshot = %+v, want used=1 remaining=0", snap)
	}
}

func TestCodeModeAgentsE2E_UnawaitedSpawnNoticeAndCrossCellWaitError(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	childBlock := make(chan struct{})
	t.Cleanup(func() { close(childBlock) })

	cell1 := `
const pending = await agents.spawn({
  agent_type: "explorer",
  delegation_allowance: 0,
  prompt: "SLOW_UNAWAITED_CHILD",
  intent: "Spawn child without awaiting in cell 1",
});
return { spawned: pending.id };
`
	cell2 := `
try {
  await pending.wait();
  return { threw: false };
} catch (e) {
  return { threw: true, message: String(e) };
}
`

	var (
		rootRound atomic.Int32
		mu        sync.Mutex
		out1      string
		out2      string
		err2      bool
	)
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(ctx context.Context, req llm.Request) (llm.Response, error) {
			if requestContainsUserMarker(req, "SLOW_UNAWAITED_CHILD") {
				select {
				case <-childBlock:
				case <-ctx.Done():
					return llm.Response{}, ctx.Err()
				}
				return agenttest.FinalResponse("late"), nil
			}
			switch rootRound.Add(1) {
			case 1:
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_spawn_1", cell1, "Spawning unawaited child in cell 1")), nil
			case 2:
				o1, _ := extractToolResultContent(req, "rc_spawn_1")
				mu.Lock()
				out1 = o1
				mu.Unlock()
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_wait_2", cell2, "Attempting cross-cell wait on torn-down handle")), nil
			default:
				o2, e2 := extractToolResultContent(req, "rc_wait_2")
				mu.Lock()
				out2, err2 = o2, e2
				mu.Unlock()
				return agenttest.FinalResponse("done"), nil
			}
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	root, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		MaxSubagentDepth:  2,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	if _, err := root.ProcessInput(tripwireCtx(t), "test unawaited spawn notice", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	mu.Lock()
	got1, got2, gotErr2 := out1, out2, err2
	mu.Unlock()

	if !strings.Contains(got1, "[torn_down_agents]") || !strings.Contains(got1, "await handle.wait()") {
		t.Fatalf("cell 1 output missing [torn_down_agents] notice:\n%s", got1)
	}
	if gotErr2 || !strings.Contains(got2, "stopped when its spawning cell exited") || !strings.Contains(got2, "agents.send") {
		t.Fatalf("cell 2 cross-cell wait error missing actionable guidance (isErr=%v):\n%s", gotErr2, got2)
	}
}
