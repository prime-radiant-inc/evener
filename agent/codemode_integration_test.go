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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appoverlay"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

var realCodeWorkerBinFixture struct {
	once sync.Once
	path string
	skip string
	err  error
}

// realCodeModeEvenerBinary compiles ../cmd/evener once per test binary into
// sharedAgentTempRoot (cleaned up by agent's TestMain) with CGO_ENABLED=0 so
// Linux bwrap runs a static zero-lib binary. Outside the mono-repo checkout
// (e.g. go-module-consumer-check), it skips gracefully.
func realCodeModeEvenerBinary(t *testing.T) string {
	t.Helper()
	realCodeWorkerBinFixture.once.Do(func() {
		repoRoot, err := filepath.Abs("..")
		if err != nil {
			realCodeWorkerBinFixture.err = fmt.Errorf("resolve repo root: %w", err)
			return
		}
		cmdDir := filepath.Join(repoRoot, "cmd", "evener")
		if info, err := os.Stat(cmdDir); err != nil || !info.IsDir() {
			realCodeWorkerBinFixture.skip = "cmd/evener not present beside agent module"
			return
		}
		var outDir string
		if sharedAgentTempRoot != "" {
			outDir, err = os.MkdirTemp(sharedAgentTempRoot, "evener-codemode-bin-*")
		} else {
			outDir, err = os.MkdirTemp("", "evener-codemode-bin-*")
		}
		if err != nil {
			realCodeWorkerBinFixture.err = fmt.Errorf("create binary temp dir: %w", err)
			return
		}
		outPath := filepath.Join(outDir, "evener")
		cmd := exec.Command("go", "build", "-o", outPath, "./cmd/evener")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			realCodeWorkerBinFixture.err = fmt.Errorf("go build ./cmd/evener: %w\n%s", err, string(out))
			return
		}
		realCodeWorkerBinFixture.path = outPath
	})
	if realCodeWorkerBinFixture.skip != "" {
		t.Skip(realCodeWorkerBinFixture.skip)
	}
	if realCodeWorkerBinFixture.err != nil {
		t.Fatalf("%v", realCodeWorkerBinFixture.err)
	}
	return realCodeWorkerBinFixture.path
}

// codeModeCallbackAdapter implements llm.ProviderAdapter with a concurrency-safe
// handler invoked on every Complete call (supporting multi-round turns,
// concurrent llm.map batches, and depth-2 recursive delegates without lock contention).
type codeModeCallbackAdapter struct {
	provider string
	handle   func(ctx context.Context, req llm.Request) (llm.Response, error)
}

func (a *codeModeCallbackAdapter) Name() string { return a.provider }

func (a *codeModeCallbackAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	resp, err := a.handle(ctx, req)
	if err == nil {
		if resp.Provider == "" {
			resp.Provider = a.provider
		}
		if resp.Model == "" {
			resp.Model = req.Model
		}
	}
	return resp, err
}

func (a *codeModeCallbackAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func makeRunCodeToolCall(id, code, intent string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{
		"code":   code,
		"intent": intent,
	})
	return llm.ToolCallData{
		ID:        id,
		Name:      "run_code",
		Type:      "function",
		Arguments: raw,
	}
}

func makeWebSearchOpenAIProfile() *provider.Profile {
	base := NewOpenAIProfile("gpt-5.2")
	resolved := base.Resolved()
	wsTrue := true
	ctxWin := 128_000
	resolved.Protocol = registry.ProtocolOpenAIResponses
	resolved.Surface = "openai"
	resolved.Caps.WebSearch = &wsTrue
	resolved.Caps.ContextWindow = &ctxWin
	return base.WithResolved(resolved)
}

func extractToolResultContent(req llm.Request, callID string) (string, bool) {
	for _, msg := range slices.Backward(req.Messages) {
		if msg.Role != llm.RoleTool {
			continue
		}
		for _, part := range msg.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				s, _ := part.ToolResult.Content.(string)
				return s, part.ToolResult.IsError
			}
		}
	}
	return "", false
}

func hasForwardedImageInMessages(req llm.Request, wantMediaType string) bool {
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentImage && part.Image != nil && len(part.Image.Data) > 0 && part.Image.MediaType == wantMediaType {
				return true
			}
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil &&
				len(part.ToolResult.ImageData) > 0 && part.ToolResult.ImageMediaType == wantMediaType {
				return true
			}
		}
	}
	return false
}

// TestCodeModeE2E_HybridAndCodeModeOnly drives the real compiled evener
// _code-worker binary (under real Linux bwrap when capable) end-to-end through
// Session.ProcessInput in both Hybrid and CodeModeOnly modes.
func TestCodeModeE2E_HybridAndCodeModeOnly(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)

	t.Run("hybrid_mode_executes_real_js_cell", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		stateDir := t.TempDir()
		target := filepath.Join(wsDir, "data.txt")
		if err := os.WriteFile(target, []byte("alpha=10\nbeta=32\n"), 0o600); err != nil {
			t.Fatalf("write data.txt: %v", err)
		}

		jsCode := fmt.Sprintf(`
const r = await tools.read_file({ file_path: %q, intent: "Reading data file" });
const vals = lines(r.content).map((l) => Number(l.split("=")[1]));
return { sum: vals[0] + vals[1] };
`, target)

		var round int
		var sawStubOnTurn1 bool
		var observedToolOutput string
		adapter := &codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				round++
				if round == 1 {
					for _, td := range req.Tools {
						if td.Name == "run_code" {
							sawStubOnTurn1 = true
							break
						}
					}
					return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_hyb_1", jsCode, "Summing values in code")), nil
				}
				out, isErr := extractToolResultContent(req, "rc_hyb_1")
				if isErr {
					t.Errorf("hybrid run_code returned error: %s", out)
				}
				observedToolOutput = out
				return agenttest.FinalResponse("sum=42"), nil
			},
		}

		c := llm.NewClient()
		c.Register(adapter)
		sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
			StateDir:          stateDir,
			CodeMode:          true,
			TurnEndsProcess:   true,
			ToolMode:          ToolModeHybrid,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)

		reply, err := sess.ProcessInput(tripwireCtx(t), "sum data.txt", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if !sawStubOnTurn1 {
			t.Fatal("hybrid Turn-1 req.Tools missing run_code")
		}
		if !strings.Contains(observedToolOutput, `"sum":42`) {
			t.Fatalf("run_code output = %q, want JSON containing sum:42", observedToolOutput)
		}
		if reply != "sum=42" {
			t.Fatalf("reply = %q, want sum=42", reply)
		}
	})

	t.Run("code_mode_only_rejects_direct_read_allows_goal_and_image_and_suppresses_web_search", func(t *testing.T) {
		t.Parallel()
		wsDir := t.TempDir()
		stateDir := t.TempDir()

		secretFile := filepath.Join(wsDir, "secret.txt")
		if err := os.WriteFile(secretFile, []byte("DIRECT_READ_FORBIDDEN_SENTINEL"), 0o600); err != nil {
			t.Fatalf("write secret.txt: %v", err)
		}

		imgPath := filepath.Join(wsDir, "pixel.png")
		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
		var pngBuf bytes.Buffer
		if err := png.Encode(&pngBuf, img); err != nil {
			t.Fatalf("png.Encode: %v", err)
		}
		if err := os.WriteFile(imgPath, pngBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write pixel.png: %v", err)
		}

		jsCode := fmt.Sprintf(`
const media = await tools.read_file({ file_path: %q, intent: "Reading pixel image" });
const attached = await image(media.mediaRef);
return { attached: attached.attached, kind: media.kind };
`, imgPath)

		var mu sync.Mutex
		var reqs []llm.Request
		var round int
		var directReadIsErr bool
		var directReadOut string
		var goalIsErr bool
		var sawForwardedPNG bool

		adapter := &codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				mu.Lock()
				reqs = append(reqs, req)
				round++
				r := round
				mu.Unlock()

				if r == 1 {
					directReadArgs, _ := json.Marshal(map[string]any{
						"file_path": secretFile,
						"intent":    "Attempting direct read",
					})
					goalArgs, _ := json.Marshal(map[string]any{
						"status": "complete",
						"intent": "Updating goal",
					})
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "direct_read_1", Name: "read_file", Type: "function", Arguments: directReadArgs}},
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "direct_goal_1", Name: "update_goal", Type: "function", Arguments: goalArgs}},
								{Kind: llm.ContentToolCall, ToolCall: func() *llm.ToolCallData {
									tc := makeRunCodeToolCall("rc_img_1", jsCode, "Forwarding PNG via image()")
									return &tc
								}()},
							},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}, nil
				}
				directReadOut, directReadIsErr = extractToolResultContent(req, "direct_read_1")
				_, goalIsErr = extractToolResultContent(req, "direct_goal_1")
				sawForwardedPNG = hasForwardedImageInMessages(req, "image/png")
				return agenttest.FinalResponse("code-mode-only-ok"), nil
			},
		}

		c := llm.NewClient()
		c.Register(adapter)
		sess, err := NewSession(c, withTestSessionNamer(c, makeWebSearchOpenAIProfile()), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
			StateDir:          stateDir,
			CodeMode:          true,
			TurnEndsProcess:   true,
			ToolMode:          ToolModeCodeModeOnly,
			CodeWorkerCommand: []string{bin, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)

		if _, err := sess.SetGoal(tripwireCtx(t), "Verify code_mode_only update_goal access"); err != nil {
			t.Fatalf("SetGoal: %v", err)
		}

		reply, err := sess.ProcessInput(tripwireCtx(t), "inspect image", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if reply != "code-mode-only-ok" {
			t.Fatalf("reply = %q, want code-mode-only-ok", reply)
		}
		if !directReadIsErr {
			t.Fatalf("direct read_file succeeded in CodeModeOnly: output=%q", directReadOut)
		}
		if strings.Contains(directReadOut, "DIRECT_READ_FORBIDDEN_SENTINEL") {
			t.Fatalf("hidden direct read_file leaked file content in CodeModeOnly")
		}
		if goalIsErr {
			t.Fatal("direct update_goal failed in CodeModeOnly, want allowed")
		}
		if !sawForwardedPNG {
			t.Fatal("expected forwarded image/png attachment on subsequent model request")
		}
		for i, req := range reqs {
			if req.WebSearch {
				t.Fatalf("CodeModeOnly req[%d].WebSearch = true, want false", i)
			}
			for _, td := range req.Tools {
				if td.Name == "read_file" {
					t.Fatalf("CodeModeOnly req[%d] advertised hidden direct tool read_file", i)
				}
			}
		}
	})
}

// TestCodeModeE2E_WorkspacePersistenceAcrossTurnsKillAndRestore verifies L2
// workspace persistence (including >256 KiB spilled string and Uint8Array blobs)
// across turns, across a forced worker kill/respawn, and across Session.Close +
// RestoreSessionFromMetaWithConfig using the real compiled _code-worker binary.
func TestCodeModeE2E_WorkspacePersistenceAcrossTurnsKillAndRestore(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	var scriptMu sync.Mutex
	var nextCellCode string
	var lastRunCodeOutput string
	var lastRunCodeErr bool

	var turnPhase atomic.Int32
	makeAdapter := func() *codeModeCallbackAdapter {
		return &codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				step := turnPhase.Add(1)
				if step%2 == 1 {
					scriptMu.Lock()
					code := nextCellCode
					scriptMu.Unlock()
					callID := fmt.Sprintf("rc_ws_%d", step)
					return agenttest.ToolCallResponse(makeRunCodeToolCall(callID, code, "Running workspace cell")), nil
				}
				callID := fmt.Sprintf("rc_ws_%d", step-1)
				out, isErr := extractToolResultContent(req, callID)
				scriptMu.Lock()
				lastRunCodeOutput = out
				lastRunCodeErr = isErr
				scriptMu.Unlock()
				return agenttest.FinalResponse("turn-done"), nil
			},
		}
	}

	runCell := func(s *Session, code string) string {
		t.Helper()
		scriptMu.Lock()
		nextCellCode = code
		lastRunCodeOutput = ""
		lastRunCodeErr = false
		scriptMu.Unlock()
		if _, err := s.ProcessInput(tripwireCtx(t), "run", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		scriptMu.Lock()
		defer scriptMu.Unlock()
		if lastRunCodeErr {
			t.Fatalf("run_code cell failed: %s", lastRunCodeOutput)
		}
		return lastRunCodeOutput
	}

	c1 := llm.NewClient()
	c1.Register(makeAdapter())
	sess, err := NewSession(c1, withTestSessionNamer(c1, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		TurnEndsProcess:   true,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Turn 1: seed scalar, Map, live-only closure, and >256 KiB spilled string + Uint8Array blobs.
	out1 := runCell(sess, `
let counter = 7;
const warmOnly = () => "warm";
const tbl = new Map([["alpha", 101]]);
const bigStr = "B".repeat(270000) + "-PERSIST-TAIL";
const bigBin = new Uint8Array(270000);
for (let i = 0; i < bigBin.length; i++) bigBin[i] = (i * 13 + 5) & 255;
return { counter, strLen: bigStr.length, binLen: bigBin.length };
`)
	if !strings.Contains(out1, `"counter":7`) || !strings.Contains(out1, `"strLen":270013`) {
		t.Fatalf("turn 1 output = %q", out1)
	}

	// Turn 2 (warm worker): mutate counter and verify warm closure + spilled blobs remain intact.
	out2 := runCell(sess, `
counter += 5;
return { counter, warm: typeof warmOnly === "function", tail: bigStr.endsWith("-PERSIST-TAIL"), mapVal: tbl.get("alpha") };
`)
	if !strings.Contains(out2, `"counter":12`) || !strings.Contains(out2, `"warm":true`) || !strings.Contains(out2, `"tail":true`) || !strings.Contains(out2, `"mapVal":101`) {
		t.Fatalf("turn 2 output = %q", out2)
	}

	// Kill the live worker so Turn 3 must respawn a cold bwrap worker and rehydrate
	// from code_workspace/ including both spilled blobs (losing the warm-only closure).
	sess.codeWorkerPool.CloseSessionWorker(sess.id)

	verifyCode := `
let binOK = bigBin instanceof Uint8Array && bigBin.length === 270000;
for (let i = 0; i < 270000 && binOK; i += 211) {
  if (bigBin[i] !== ((i * 13 + 5) & 255)) binOK = false;
}
return {
  counter,
  coldRespawned: typeof warmOnly === "undefined",
  mapVal: tbl instanceof Map ? tbl.get("alpha") : -1,
  strOK: typeof bigStr === "string" && bigStr.length === 270013 && bigStr.endsWith("-PERSIST-TAIL"),
  binOK,
};
`
	out3 := runCell(sess, verifyCode)
	if !strings.Contains(out3, `"counter":12`) || !strings.Contains(out3, `"coldRespawned":true`) || !strings.Contains(out3, `"mapVal":101`) || !strings.Contains(out3, `"strOK":true`) || !strings.Contains(out3, `"binOK":true`) {
		t.Fatalf("turn 3 (after worker kill/respawn) output = %q", out3)
	}

	// Close the session completely and restore from persisted metadata + transcript.
	meta := sess.Meta()
	sess.Close()

	c2 := llm.NewClient()
	c2.Register(makeAdapter())
	restored, err := RestoreSessionFromMetaWithConfig(c2, withTestSessionNamer(c2, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), meta, RestoreSessionConfig{
		StateDir:          stateDir,
		CodeWorkerCommand: []string{bin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)

	out4 := runCell(restored, verifyCode)
	if !strings.Contains(out4, `"counter":12`) || !strings.Contains(out4, `"mapVal":101`) || !strings.Contains(out4, `"strOK":true`) || !strings.Contains(out4, `"binOK":true`) {
		t.Fatalf("turn 4 (after Close + RestoreSession) output = %q", out4)
	}
}

// TestCodeModeE2E_LLMMapZeroToolWireAndClosedSchemas verifies:
//   - real llm.map inside QuickJS issues zero-tool, zero-tool_choice,
//     zero-web_search singlecall requests (verified on both llm.Request and
//     serialized OpenAI Responses wire JSON bodies), and
//   - file:// schema $ref rejection across all 5 surfaces: singlecall,
//     agents.run, tools.delegate, llm.Generate, and tool.Registry.Register.
func TestCodeModeE2E_LLMMapZeroToolWireAndClosedSchemas(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	// Plant a real readable JSON schema file that no surface may ever open.
	secretSchemaPath := filepath.Join(t.TempDir(), "secret-schema.json")
	if err := os.WriteFile(secretSchemaPath, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write secret schema: %v", err)
	}
	fileRef := "file://" + secretSchemaPath
	evilSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"leaked": map[string]any{"$ref": fileRef},
		},
		"required":             []any{"leaked"},
		"additionalProperties": false,
	}

	prof := makeWebSearchOpenAIProfile()
	resolved := prof.Resolved()

	var mu sync.Mutex
	var subLMReqs []llm.Request
	var outerRound int
	var cellOutput string
	var cellIsErr bool

	jsCode := fmt.Sprintf(`
const batchSchema = {
  type: "object",
  properties: { item: { type: "string" }, score: { type: "integer" } },
  required: ["item", "score"],
  additionalProperties: false,
};
const mapped = await llm.map(
  ["alpha", "beta", "gamma"],
  (item) => "classify:" + item,
  { concurrency: 2, schema: batchSchema, intent: "Classifying batch items" }
);

const evil = {
  type: "object",
  properties: { leaked: { "$ref": %q } },
  required: ["leaked"],
  additionalProperties: false,
};

let singlecallRejected = false;
try {
  await llm.query("probe", { schema: evil });
} catch (e) {
  singlecallRejected = (e instanceof SchemaValidationError) || (e instanceof Error);
}

let agentsRunRejected = false;
try {
  await agents.run({ prompt: "probe", schema: evil });
} catch (e) {
  agentsRunRejected = (e instanceof Error);
}

let delegateRejected = false;
try {
  await tools.delegate({ prompt: "probe", result_schema: evil });
} catch (e) {
  delegateRejected = (e instanceof ToolError) || (e instanceof Error);
}

return {
  mapped,
  singlecall_rejected: singlecallRejected,
  agents_run_rejected: agentsRunRejected,
  delegate_rejected: delegateRejected,
};
`, fileRef)

	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			if req.RequireNoTools {
				mu.Lock()
				subLMReqs = append(subLMReqs, req)
				mu.Unlock()
				promptText := ""
				for _, m := range req.Messages {
					if m.Role == llm.RoleUser {
						promptText = m.Text()
					}
				}
				item := strings.TrimPrefix(promptText, "classify:")
				payload, _ := json.Marshal(map[string]any{"item": item, "score": len(item)})
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(string(payload)),
					Usage:    llm.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
				}, nil
			}

			mu.Lock()
			outerRound++
			r := outerRound
			mu.Unlock()
			if r == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_map_1", jsCode, "Running llm.map and schema probes")), nil
			}
			out, isErr := extractToolResultContent(req, "rc_map_1")
			mu.Lock()
			cellOutput = out
			cellIsErr = isErr
			mu.Unlock()
			return agenttest.FinalResponse("map-done"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, withTestSessionNamer(c, prof), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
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
	t.Cleanup(sess.Close)

	if _, err := sess.ProcessInput(tripwireCtx(t), "run batch", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if cellIsErr {
		t.Fatalf("run_code failed: %s", cellOutput)
	}

	// Parse JSON result line before any workspace manifest footer.
	firstLine, _, _ := strings.Cut(strings.TrimSpace(cellOutput), "\n")
	var got struct {
		Mapped []struct {
			Item  string `json:"item"`
			Score int    `json:"score"`
		} `json:"mapped"`
		SinglecallRejected bool `json:"singlecall_rejected"`
		AgentsRunRejected  bool `json:"agents_run_rejected"`
		DelegateRejected   bool `json:"delegate_rejected"`
	}
	if err := json.Unmarshal([]byte(firstLine), &got); err != nil {
		t.Fatalf("decode cell output %q: %v", cellOutput, err)
	}
	if len(got.Mapped) != 3 || got.Mapped[0].Item != "alpha" || got.Mapped[1].Item != "beta" || got.Mapped[2].Item != "gamma" {
		t.Fatalf("llm.map result = %+v, want [alpha beta gamma] in order", got.Mapped)
	}
	if !got.SinglecallRejected || !got.AgentsRunRejected || !got.DelegateRejected {
		t.Fatalf("file:// schema rejection flags = %+v, want all true", got)
	}
	// Zero child delegates may have been spawned by rejected agents.run / tools.delegate.
	if snap := sess.delegateController.Snapshot(); len(snap.rows) != 0 {
		t.Fatalf("rejected file:// schema spawned %d delegates, want 0", len(snap.rows))
	}

	// Verify zero-tool / zero-tool_choice / zero-web_search wire bodies on every singlecall request.
	mu.Lock()
	captured := slices.Clone(subLMReqs)
	mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("captured singlecall requests = %d, want 3 (file:// probe must fail before provider call)", len(captured))
	}
	for i, req := range captured {
		if !req.RequireNoTools {
			t.Fatalf("subLM[%d].RequireNoTools = false, want true", i)
		}
		if len(req.Tools) != 0 || req.ToolChoice != nil || req.WebSearch {
			t.Fatalf("subLM[%d] leaked tools/web_search on Request: tools=%d toolChoice=%v webSearch=%v",
				i, len(req.Tools), req.ToolChoice, req.WebSearch)
		}
		shaped := llm.ShapeRequest(req, resolved)
		body, err := (&responses.Protocol{}).BuildBody(shaped, resolved)
		if err != nil {
			t.Fatalf("BuildBody subLM[%d]: %v", i, err)
		}
		rawBody, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal wire body subLM[%d]: %v", i, err)
		}
		var wireMap map[string]any
		if err := json.Unmarshal(rawBody, &wireMap); err != nil {
			t.Fatalf("unmarshal wire body subLM[%d]: %v", i, err)
		}
		for _, forbidden := range []string{"tools", "tool_choice", "web_search", "search_options"} {
			if _, exists := wireMap[forbidden]; exists {
				t.Fatalf("subLM[%d] wire body leaked %q: %s", i, forbidden, string(rawBody))
			}
		}
	}

	// Surface 1 (direct singlecall): ErrExternalSchemaRef.
	scRes := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
		Prompt: "direct probe",
		Schema: evilSchema,
	})
	if !errors.Is(scRes.Err, llm.ErrExternalSchemaRef) {
		t.Fatalf("CompleteSingleShot(file://) err = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", scRes.Err)
	}

	// Surface 4 (llm.Generate): ErrExternalSchemaRef without calling provider.
	genClient := llm.NewClient()
	genCalled := false
	genClient.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		genCalled = true
		return agenttest.FinalResponse("should-not-run")
	}))
	genPrompt := "probe"
	_, genErr := llm.Generate(tripwireCtx(t), llm.GenerateOptions{
		Client:   genClient,
		Provider: "openai",
		Model:    "gpt-5.2",
		Prompt:   &genPrompt,
		Tools: []llm.Tool{{
			Definition: llm.ToolDefinition{
				Name:       "evil_tool",
				Parameters: evilSchema,
			},
			Execute: func(context.Context, any) (any, error) { return "no", nil },
		}},
	})
	if !errors.Is(genErr, llm.ErrExternalSchemaRef) {
		t.Fatalf("llm.Generate(file://) err = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", genErr)
	}
	if genCalled {
		t.Fatal("llm.Generate invoked provider despite file:// schema ref")
	}

	// Surface 5 (tool.Registry.Register): ErrExternalSchemaRef.
	reg := tool.NewRegistry()
	regErr := reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "evil_registered_tool",
			Description: "test schema closure",
			Parameters:  evilSchema,
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "no", nil
		},
	})
	if !errors.Is(regErr, llm.ErrExternalSchemaRef) {
		t.Fatalf("registry.Register(file://) err = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", regErr)
	}
}

// TestCodeModeE2E_PromiseAllConcurrentEditsAndReadAfterWrite runs real
// Promise.all([tools.edit_file, tools.edit_file, tools.read_file]) inside
// QuickJS in real bwrap across repeated rounds, proving zero lost edits and
// arrival-ordered post-write reads.
func TestCodeModeE2E_PromiseAllConcurrentEditsAndReadAfterWrite(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	target := filepath.Join(wsDir, "concurrent.txt")
	if err := os.WriteFile(target, []byte("a=0\nb=0\n"), 0o600); err != nil {
		t.Fatalf("write concurrent.txt: %v", err)
	}

	jsCode := fmt.Sprintf(`
const path = %q;
const observed = [];
for (let i = 0; i < 6; i++) {
  const [e1, e2, r] = await Promise.all([
    tools.edit_file({
      file_path: path,
      edits: [{ old_string: "a=" + i, new_string: "a=" + (i + 1) }],
      intent: "Incrementing a to " + (i + 1),
    }),
    tools.edit_file({
      file_path: path,
      edits: [{ old_string: "b=" + i, new_string: "b=" + (i + 1) }],
      intent: "Incrementing b to " + (i + 1),
    }),
    tools.read_file({
      file_path: path,
      intent: "Reading post-edit round " + (i + 1),
    }),
  ]);
  observed.push({ round: i + 1, content: r.content });
}
return { observed };
`, target)

	var round int
	var toolOut string
	var toolErr bool
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			round++
			if round == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_par_1", jsCode, "Running Promise.all edits + read")), nil
			}
			toolOut, toolErr = extractToolResultContent(req, "rc_par_1")
			return agenttest.FinalResponse("edits-done"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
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

	if _, err := sess.ProcessInput(tripwireCtx(t), "run concurrent edits", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if toolErr {
		t.Fatalf("run_code failed: %s", toolOut)
	}

	firstLine, _, _ := strings.Cut(strings.TrimSpace(toolOut), "\n")
	var res struct {
		Observed []struct {
			Round   int    `json:"round"`
			Content string `json:"content"`
		} `json:"observed"`
	}
	if err := json.Unmarshal([]byte(firstLine), &res); err != nil {
		t.Fatalf("decode output %q: %v", toolOut, err)
	}
	if len(res.Observed) != 6 {
		t.Fatalf("observed rounds = %d, want 6", len(res.Observed))
	}
	for _, obs := range res.Observed {
		want := fmt.Sprintf("1\ta=%d\n2\tb=%d\n", obs.Round, obs.Round)
		if obs.Content != want {
			t.Fatalf("round %d read_file saw %q, want post-write %q (read-after-write ordering violated)", obs.Round, obs.Content, want)
		}
	}
	finalBytes, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read final file: %v", err)
	}
	if string(finalBytes) != "a=6\nb=6\n" {
		t.Fatalf("final file content = %q, want a=6\\nb=6\\n", string(finalBytes))
	}
}

// TestCodeModeE2E_EvaluatorOptimizerWorkflowAndAppOverlay runs an
// evaluator-optimizer loop inside a single real run_code cell using phase(),
// log(), nested tools.* with intent, and llm.query({schema: {pass, feedback}}),
// verifying EventCodeCallActivity telemetry, Turn.CodeCalls.Phases, and live
// appoverlay progress deltas.
func TestCodeModeE2E_EvaluatorOptimizerWorkflowAndAppOverlay(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	draftPath := filepath.Join(wsDir, "draft.txt")

	jsCode := fmt.Sprintf(`
await phase("draft");
await log("starting evaluator-optimizer loop");
let text = "v1-initial";
let attempts = 0;
for (let i = 1; i <= 3; i++) {
  attempts = i;
  await tools.write_file({
    file_path: %q,
    content: text,
    intent: "Writing draft iteration " + i,
  });
  const verdict = await llm.query("grade:" + text, {
    schema: {
      type: "object",
      properties: {
        pass: { type: "boolean" },
        feedback: { type: "string" },
      },
      required: ["pass", "feedback"],
      additionalProperties: false,
    },
    intent: "Evaluating draft iteration " + i,
  });
  if (verdict.pass) break;
  text = verdict.feedback;
}
await phase("verify");
const finalRead = await tools.read_file({ file_path: %q, intent: "Verifying final draft" });
return { attempts, finalContent: finalRead.content };
`, draftPath, draftPath)

	var evalCalls atomic.Int32
	var outerRound atomic.Int32
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			if req.RequireNoTools {
				n := evalCalls.Add(1)
				if n == 1 {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message:  llm.Assistant(`{"pass":false,"feedback":"v2-revised"}`),
						Usage:    llm.Usage{InputTokens: 25, OutputTokens: 12, TotalTokens: 37},
					}, nil
				}
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"pass":true,"feedback":"accepted"}`),
					Usage:    llm.Usage{InputTokens: 28, OutputTokens: 10, TotalTokens: 38},
				}, nil
			}
			if outerRound.Add(1) == 1 {
				return agenttest.ToolCallResponse(makeRunCodeToolCall("rc_evalopt_1", jsCode, "Running evaluator-optimizer workflow")), nil
			}
			return agenttest.FinalResponse("workflow-complete"), nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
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

	seenEvents, stopCapture := captureEvents(sess)
	t.Cleanup(stopCapture)

	if _, err := sess.ProcessInput(tripwireCtx(t), "optimize draft", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	stopCapture()

	// Verify final file written by iteration 2.
	gotFile, err := os.ReadFile(draftPath)
	if err != nil {
		t.Fatalf("read draft.txt: %v", err)
	}
	if string(gotFile) != "v2-revised" {
		t.Fatalf("draft.txt = %q, want v2-revised", string(gotFile))
	}

	// Verify EventCodeCallActivity telemetry AND live appoverlay progress deltas.
	overlay := appoverlay.New(appoverlay.NewBudget(appoverlay.DefaultBudgetBytes))
	var activities []events.CodeCallActivityData
	var overlayProgressDeltas int
	var recordedAssistant bool

	for _, ev := range *seenEvents {
		if ev.Kind == events.EventToolCallStart {
			if tc, ok := ev.Data.(events.ToolCallStartData); ok && tc.CallID == "rc_evalopt_1" && !recordedAssistant {
				recordedAssistant = true
				overlay.Recorded(transcript.Record{
					Recorded: true,
					Ordinal:  1,
					Turn: schema.Turn{
						Kind:    schema.TurnAssistant,
						TurnID:  "t_evalopt",
						RoundID: "r_evalopt",
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind:     llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{ID: tc.CallID, Name: tc.ToolName},
							}},
						},
					},
				})
			}
		}
		changes := overlay.Event(ev)
		if ev.Kind == events.EventCodeCallActivity {
			if d, ok := ev.Data.(events.CodeCallActivityData); ok {
				activities = append(activities, d)
				for _, ch := range changes {
					if delta, ok := ch.Params.(appwire.OverlayDeltaParams); ok && delta.Field == appwire.OverlayDeltaOutput && delta.Delta != "" {
						overlayProgressDeltas++
					}
				}
			}
		}
	}

	if len(activities) == 0 {
		t.Fatal("expected EventCodeCallActivity events during evaluator-optimizer loop")
	}
	sawDraftPhase := false
	sawVerifyPhase := false
	sawIntentUnderDraft := false
	for _, a := range activities {
		if a.OuterCallID != "rc_evalopt_1" {
			t.Fatalf("activity OuterCallID = %q, want rc_evalopt_1", a.OuterCallID)
		}
		if a.Kind == "phase" && a.Phase == "draft" {
			sawDraftPhase = true
		}
		if a.Kind == "phase" && a.Phase == "verify" {
			sawVerifyPhase = true
		}
		if a.Phase == "draft" && a.Intent != "" && a.Kind == "tool" {
			sawIntentUnderDraft = true
		}
	}
	if !sawDraftPhase || !sawVerifyPhase || !sawIntentUnderDraft {
		t.Fatalf("missing expected activity fields: draft=%v verify=%v intentUnderDraft=%v activities=%+v",
			sawDraftPhase, sawVerifyPhase, sawIntentUnderDraft, activities)
	}
	if overlayProgressDeltas == 0 {
		t.Fatalf("appoverlay emitted 0 live progress deltas from %d CodeCallActivity events", len(activities))
	}

	// Verify persisted Turn.CodeCalls.Phases in the transcript.
	sess.Close()
	td, err := readTranscriptFull(context.Background(), transcriptPath(stateDir, sess.ID()), "")
	if err != nil {
		t.Fatalf("readTranscriptFull: %v", err)
	}
	var recordedPhases []string
	for _, entry := range td.Entries {
		for _, cc := range entry.Turn.CodeCalls {
			for _, p := range cc.Phases {
				recordedPhases = append(recordedPhases, p.Phase)
			}
		}
	}
	if !slices.Equal(recordedPhases, []string{"draft", "verify"}) {
		t.Fatalf("Turn.CodeCalls.Phases = %v, want [draft verify]", recordedPhases)
	}
}

// TestCodeModeE2E_ExactFiveSurfaceTokenEquality runs a real run_code + llm.map
// session and verifies exact token-count equality across contextmgr.Manager
// (CumulativeUsage), TurnToolResults.Usage, apptranscript.UsageTotalFromFile,
// transcriptindex.DerivedTotals, atif.Convert, and evalCollector.
func TestCodeModeE2E_ExactFiveSurfaceTokenEquality(t *testing.T) {
	t.Parallel()
	bin := realCodeModeEvenerBinary(t)
	wsDir := t.TempDir()
	stateDir := t.TempDir()

	// Distinct usages for 2 outer assistant turns + 3 llm.map sub-LM calls.
	assist1CR := 30
	assist1Usage := llm.Usage{InputTokens: 200, OutputTokens: 50, CacheReadTokens: &assist1CR, TotalTokens: 280}
	assist2CR := 20
	assist2Usage := llm.Usage{InputTokens: 120, OutputTokens: 40, CacheReadTokens: &assist2CR, TotalTokens: 180}

	subCR1, subCR2, subCW2, subCR3 := 10, 15, 8, 5
	subUsages := []llm.Usage{
		{InputTokens: 60, OutputTokens: 20, CacheReadTokens: &subCR1, TotalTokens: 90},
		{InputTokens: 40, OutputTokens: 25, CacheReadTokens: &subCR2, CacheWriteTokens: &subCW2, TotalTokens: 88},
		{InputTokens: 50, OutputTokens: 15, CacheReadTokens: &subCR3, TotalTokens: 70},
	}

	wantIn := 200 + 120 + 60 + 40 + 50    // 470
	wantOut := 50 + 40 + 20 + 25 + 15     // 150
	wantCR := 30 + 20 + 10 + 15 + 5       // 80
	wantCW := 8                           // 8
	wantTotal := 280 + 180 + 90 + 88 + 70 // 708
	wantSubIn := 60 + 40 + 50             // 150
	wantSubOut := 20 + 25 + 15            // 60
	wantSubTotal := 90 + 88 + 70          // 248

	jsCode := `
const results = await llm.map(["a", "b", "c"], (x) => "score:" + x, { concurrency: 1 });
return { count: results.length };
`

	var subIdx atomic.Int32
	var outerIdx atomic.Int32
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			if req.RequireNoTools {
				i := int(subIdx.Add(1)) - 1
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant("ok"),
					Usage:    subUsages[i],
				}, nil
			}
			if outerIdx.Add(1) == 1 {
				resp := agenttest.ToolCallResponse(makeRunCodeToolCall("rc_tok_1", jsCode, "Running llm.map for token accounting"))
				resp.Usage = assist1Usage
				return resp, nil
			}
			resp := agenttest.FinalResponse("tokens-counted")
			resp.Usage = assist2Usage
			return resp, nil
		},
	}

	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(wsDir), SessionConfig{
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

	collector := newEvalCollector("code-mode", "openai/gpt-5.2", "five-surface-parity")
	seenEvents, stopCapture := captureEvents(sess)
	t.Cleanup(stopCapture)

	if _, err := sess.ProcessInput(tripwireCtx(t), "count tokens", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	stopCapture()

	for _, ev := range *seenEvents {
		collector.ProcessEvent(ev)
	}

	// Surface 1: contextmgr.Manager CumulativeUsage.
	cmUsage := sess.CumulativeUsageSnapshot()
	if cmUsage.InputTokens != wantIn || cmUsage.OutputTokens != wantOut || cmUsage.TotalTokens != wantTotal ||
		cmUsage.CacheReadTokens == nil || *cmUsage.CacheReadTokens != wantCR ||
		cmUsage.CacheWriteTokens == nil || *cmUsage.CacheWriteTokens != wantCW {
		t.Fatalf("contextmgr CumulativeUsage = %+v, want in=%d out=%d total=%d cr=%d cw=%d",
			cmUsage, wantIn, wantOut, wantTotal, wantCR, wantCW)
	}

	// Surface 2: evalCollector Metrics (TurnCount must remain 2, not 5).
	evMetrics := collector.Metrics()
	if evMetrics.TurnCount != 2 {
		t.Fatalf("evalCollector TurnCount = %d, want 2", evMetrics.TurnCount)
	}
	if evMetrics.TotalInputTokens != wantIn || evMetrics.TotalOutputTokens != wantOut || evMetrics.TotalTokens != wantTotal ||
		evMetrics.CacheReadTokens != wantCR || evMetrics.CacheWriteTokens != wantCW {
		t.Fatalf("evalCollector metrics = %+v, want in=%d out=%d total=%d cr=%d cw=%d",
			evMetrics, wantIn, wantOut, wantTotal, wantCR, wantCW)
	}

	// Close session so transcript is fully synced, then inspect disk surfaces.
	sessID := sess.ID()
	sess.Close()
	tPath := transcriptPath(stateDir, sessID)

	td, err := readTranscriptFull(context.Background(), tPath, "")
	if err != nil {
		t.Fatalf("readTranscriptFull: %v", err)
	}

	// Surface 3: TurnToolResults.Usage on transcript equals exact sub-LM rollup.
	var foundToolResultsUsage bool
	for _, entry := range td.Entries {
		if entry.Turn.Kind == schema.TurnToolResults && len(entry.Turn.CodeCalls) > 0 {
			foundToolResultsUsage = true
			u := entry.Turn.Usage
			if u.InputTokens != wantSubIn || u.OutputTokens != wantSubOut || u.TotalTokens != wantSubTotal {
				t.Fatalf("TurnToolResults.Usage = %+v, want in=%d out=%d total=%d", u, wantSubIn, wantSubOut, wantSubTotal)
			}
		}
	}
	if !foundToolResultsUsage {
		t.Fatal("missing TurnToolResults entry in transcript")
	}

	wantWireUsage := appwire.EvenerUsage{
		InputTokens:     int64(wantIn),
		OutputTokens:    int64(wantOut),
		CacheReadTokens: int64(wantCR),
		TotalTokens:     int64(wantTotal),
	}

	// Surface 4: apptranscript.UsageTotalFromFile.
	appUsage, err := apptranscript.NewTurnCache().UsageTotalFromFile(tPath, transcript.DefaultMaxLineBytes, 0)
	if err != nil {
		t.Fatalf("UsageTotalFromFile: %v", err)
	}
	if appUsage == nil || *appUsage != wantWireUsage {
		t.Fatalf("apptranscript UsageTotalFromFile = %+v, want %+v", appUsage, wantWireUsage)
	}

	// Surface 5: transcriptindex.DerivedTotals.
	idx, err := transcriptindex.Open(tPath, t.TempDir())
	if err != nil {
		t.Fatalf("transcriptindex.Open: %v", err)
	}
	defer idx.Close() //nolint:errcheck
	idxUsage, _, err := idx.DerivedTotals(0)
	if err != nil {
		t.Fatalf("DerivedTotals: %v", err)
	}
	if idxUsage == nil || *idxUsage != wantWireUsage {
		t.Fatalf("transcriptindex DerivedTotals = %+v, want %+v", idxUsage, wantWireUsage)
	}

	// Surface 6: atif.Convert FinalMetrics.
	traj := atif.Convert(td.Header, td.Entries, atif.Options{})
	wantATIFPrompt := wantIn + wantCR + wantCW
	if traj.FinalMetrics.TotalPromptTokens != wantATIFPrompt ||
		traj.FinalMetrics.TotalCompletionTokens != wantOut ||
		traj.FinalMetrics.TotalCachedTokens != wantCR {
		t.Fatalf("ATIF FinalMetrics = %+v, want Prompt=%d Completion=%d Cached=%d",
			traj.FinalMetrics, wantATIFPrompt, wantOut, wantCR)
	}
	if traj.FinalMetrics.Extra["cache_miss_tokens"] != wantIn {
		t.Fatalf("ATIF cache_miss_tokens = %v, want %d", traj.FinalMetrics.Extra["cache_miss_tokens"], wantIn)
	}
}

func TestCodeModeIntegration_SleepSetTimeoutAndCommunicateGuard(t *testing.T) {
	evenerBin := realCodeModeEvenerBinary(t)
	dir := t.TempDir()
	stateDir := t.TempDir()

	profile := NewOpenAIProfile("gpt-5.2")
	var mu sync.Mutex
	var cellResult string
	round := 0
	client := llm.NewClient()
	client.Register(&codeModeCallbackAdapter{
		provider: "openai",
		handle: func(ctx context.Context, req llm.Request) (llm.Response, error) {
			if len(req.Tools) == 0 {
				return llm.Response{
					Provider: "openai",
					Model:    "gpt-5.2",
					Message:  llm.Assistant(`{"title":"sleep test"}`),
					Usage:    llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
				}, nil
			}
			mu.Lock()
			round++
			curRound := round
			mu.Unlock()
			switch curRound {
			case 1:
				code := strings.Join([]string{
					`await sleep(15);`,
					`let clearedFired = false;`,
					`const cancelId = setTimeout(() => { clearedFired = true; }, 10);`,
					`clearTimeout(cancelId);`,
					`const woke = await new Promise((resolve) => setTimeout((v) => resolve(v), 20, "timer_ok"));`,
					`let commName = "", commCode = "";`,
					`try { communicate({ message: "nope" }); } catch (e) { commName = e.name; commCode = e.code || ""; }`,
					`return { woke, clearedFired, commName, commCode };`,
				}, "\n")
				tc := makeRunCodeToolCall("tc-qjs-ergo-1", code, "verify sleep, setTimeout, and communicate guard")
				return llm.Response{
					Provider: "openai",
					Model:    "gpt-5.2",
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind:     llm.ContentToolCall,
							ToolCall: &tc,
						}},
					},
					Usage: llm.Usage{InputTokens: 50, OutputTokens: 30, TotalTokens: 80},
				}, nil
			default:
				res, _ := extractToolResultContent(req, "tc-qjs-ergo-1")
				mu.Lock()
				cellResult = res
				mu.Unlock()
				rawComm, _ := json.Marshal(map[string]any{"message": "verified", "next": "send_and_end_turn"})
				return llm.Response{
					Provider: "openai",
					Model:    "gpt-5.2",
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "tc-comm-end",
								Name:      "communicate",
								Type:      "function",
								Arguments: rawComm,
							},
						}},
					},
					Usage: llm.Usage{InputTokens: 60, OutputTokens: 10, TotalTokens: 70},
				}, nil
			}
		},
	})

	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		ToolMode:          ToolModeCodeModeOnly,
		CodeWorkerCommand: []string{evenerBin, "_code-worker"},
		testOnly:          testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(context.Background(), "check sleep, setTimeout, and communicate guard", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	mu.Lock()
	gotResult := cellResult
	mu.Unlock()
	for _, want := range []string{`"woke":"timer_ok"`, `"clearedFired":false`, `"commName":"ToolError"`, `"commCode":"outer_tool_only"`} {
		if !strings.Contains(gotResult, want) {
			t.Fatalf("cell output missing %q:\n%s", want, gotResult)
		}
	}
}
