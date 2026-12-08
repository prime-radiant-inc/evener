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
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/cheapmodel"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func spawnAgentTestCodeWorker(buildID string, script func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error)) *execenv.PipeHandle {
	hostToWorkerR, hostToWorkerW := io.Pipe()
	workerToHostR, workerToHostW := io.Pipe()
	stderrR, stderrW := io.Pipe()

	exited := make(chan struct{})
	var closeOnce sync.Once
	kill := func() {
		closeOnce.Do(func() {
			_ = hostToWorkerR.Close()
			_ = hostToWorkerW.Close()
			_ = workerToHostR.Close()
			_ = workerToHostW.Close()
			_ = stderrW.Close()
		})
	}

	var writeMu sync.Mutex
	send := func(f codemodewire.Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return codemodewire.WriteFrame(workerToHostW, f)
	}

	go func() {
		defer close(exited)
		defer func() {
			_ = stderrW.Close()
			_ = workerToHostW.Close()
		}()
		fr := codemodewire.NewFrameReader(hostToWorkerR, codemodewire.MaxFrameBytes)
		initFrame, err := fr.ReadFrame()
		if err != nil {
			return
		}
		var initPayload codemodewire.InitPayload
		_ = codemodewire.DecodePayload(initFrame, &initPayload)
		for range len(initPayload.BlobIDs) {
			for {
				bf, bErr := fr.ReadFrame()
				if bErr != nil {
					return
				}
				var ch codemodewire.BlobChunkPayload
				_ = codemodewire.DecodePayload(bf, &ch)
				if ch.EOF {
					break
				}
			}
		}
		ready, _ := codemodewire.NewFrame(codemodewire.FrameReady, initFrame.WorkerEpoch, 0, initFrame.ReqID, codemodewire.ReadyPayload{
			OK:              true,
			ProtocolVersion: codemodewire.ProtocolVersion,
			BuildID:         buildID,
		})
		if err := send(ready); err != nil {
			return
		}
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				return
			}
			switch f.Type {
			case codemodewire.FrameShutdown:
				return
			case codemodewire.FrameEvalCell:
				script(initFrame.WorkerEpoch, f, fr, send)
			}
		}
	}()

	return &execenv.PipeHandle{
		Stdin:  hostToWorkerW,
		Stdout: workerToHostR,
		Stderr: stderrR,
		PID:    2001,
		Wait: func() (int, error) {
			<-exited
			return 0, nil
		},
		Kill: kill,
	}
}

func TestCodeModeBridge_ArtifactsHonorsReadTranscriptPreToolUseHook(t *testing.T) {
	t.Parallel()

	t.Run("PreToolUse denying read_transcript blocks artifacts.read and artifacts.search identically", func(t *testing.T) {
		t.Parallel()
		sess, _ := intg_hookSession(t, `{
			"hooks": {
				"PreToolUse": [
					{"matcher": "read_transcript", "hooks": [{"type": "command", "command": "echo '{\"continue\":false,\"stopReason\":\"denied-by-policy\"}'"}]}
				]
			}
		}`)

		ref, err := sess.artifactStore.Put([]byte("alpha\nbeta\ngamma\n"))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}

		// Direct read_transcript must be denied.
		directArgs, _ := json.Marshal(map[string]any{"transcript_ref": ref})
		directRes := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "direct-rt",
			Name:      "read_transcript",
			Type:      "function",
			Arguments: directArgs,
		}, "")
		if !directRes.IsError {
			t.Fatalf("expected direct read_transcript to be denied, got output=%q", directRes.Output)
		}

		host := sess.newCodeBridgeHost(context.Background(), "outer-art", "cell-art", nil)
		_, readErr := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:  "read",
			Ref: ref,
		})
		var readArtErr *codemode.ArtifactHostError
		if !errors.As(readErr, &readArtErr) || readArtErr.Code != codeErrRejected {
			t.Fatalf("artifacts.read err = %v, want ArtifactHostError(code=%q)", readErr, codeErrRejected)
		}

		_, searchErr := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:      "search",
			Ref:     ref,
			Pattern: "beta",
		})
		var searchArtErr *codemode.ArtifactHostError
		if !errors.As(searchErr, &searchArtErr) || searchArtErr.Code != codeErrRejected {
			t.Fatalf("artifacts.search err = %v, want ArtifactHostError(code=%q)", searchErr, codeErrRejected)
		}
	})

	t.Run("PreToolUse updatedInput rewrites artifact ref and permitted ops return structured payloads", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		ref1, err := sess.artifactStore.Put([]byte("first line\nsecond match line\nthird line\n"))
		if err != nil {
			t.Fatalf("Put ref1: %v", err)
		}
		ref2, err := sess.artifactStore.Put([]byte("rewritten target content"))
		if err != nil {
			t.Fatalf("Put ref2: %v", err)
		}

		host := sess.newCodeBridgeHost(context.Background(), "outer-art-ok", "cell-art-ok", nil)

		statRaw, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "stat", Ref: ref1})
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		statMap, _ := statRaw.(map[string]any)
		if statMap["lines"] != 3 || statMap["bytes"] != int64(len("first line\nsecond match line\nthird line\n")) {
			t.Fatalf("unexpected stat result: %#v", statMap)
		}

		linesRaw, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "lines", Ref: ref1, StartLine: 2, Count: 1})
		if err != nil {
			t.Fatalf("lines: %v", err)
		}
		linesMap, _ := linesRaw.(map[string]any)
		gotLines, _ := linesMap["lines"].([]string)
		if len(gotLines) != 1 || gotLines[0] != "second match line" {
			t.Fatalf("unexpected lines result: %#v", linesMap)
		}

		searchRaw, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:           "search",
			Ref:          ref1,
			Pattern:      "MATCH",
			IgnoreCase:   true,
			ContextLines: 1,
		})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		b, _ := json.Marshal(searchRaw)
		var searchDecoded struct {
			Matches []struct {
				Line   int      `json:"line"`
				Text   string   `json:"text"`
				Before []string `json:"before"`
				After  []string `json:"after"`
			} `json:"matches"`
		}
		if err := json.Unmarshal(b, &searchDecoded); err != nil {
			t.Fatalf("unmarshal search result: %v", err)
		}
		if len(searchDecoded.Matches) != 1 || searchDecoded.Matches[0].Line != 2 || len(searchDecoded.Matches[0].Before) != 1 || len(searchDecoded.Matches[0].After) != 1 {
			t.Fatalf("unexpected search matches: %+v", searchDecoded)
		}

		// Hook rewriting transcript_ref from ref1 -> ref2 must redirect artifacts.read.
		hookSess, _ := intg_hookSession(t, `{
			"hooks": {
				"PreToolUse": [
					{"matcher": "read_transcript", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"updatedInput\":{\"transcript_ref\":\"`+ref2+`\"}}}'"}]}
				]
			}
		}`)
		// Put same ref2 into hookSess's artifact store? Easier: point hookSess.artifactStore to sess.artifactStore for test.
		origStore := hookSess.artifactStore
		hookSess.artifactStore = sess.artifactStore
		t.Cleanup(func() { hookSess.artifactStore = origStore })

		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-art-rw", "cell-art-rw", nil)
		readRaw, err := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: ref1})
		if err != nil {
			t.Fatalf("rewritten read: %v", err)
		}
		readMap, _ := readRaw.(map[string]any)
		if readMap["data"] != "rewritten target content" {
			t.Fatalf("rewritten read data = %#v, want rewritten target content", readMap["data"])
		}
	})
}

func TestRootCodeBudget_ChargesSinglecallWebFetchAndDescendantCompaction(t *testing.T) {
	t.Parallel()

	t.Run("CompleteSingleShot and web_fetch reserve and charge RootCodeBudget atomically", func(t *testing.T) {
		t.Parallel()
		var providerCalls atomic.Int32
		mkResp := func(req llm.Request) llm.Response {
			providerCalls.Add(1)
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("concise answer"),
				Usage:    llm.Usage{InputTokens: 60, OutputTokens: 40, TotalTokens: 100},
			}
		}
		adapter := newFakeAdapter("openai", repeatRespFn(mkResp, 4)...)
		client := llm.NewClient()
		client.Register(adapter)
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{
			MaxLLMQueries: 4,
			MaxAgentRuns:  2,
			MaxTokens:     250,
		})
		dir := t.TempDir()
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			CodeMode:       true,
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { sess.Close() })

		// 1. CompleteSingleShot charges 100 tokens + 1 query.
		scRes := sess.completeSingleShot(context.Background(), singlecall.Request{
			Prompt: "summarize item 1",
		})
		if scRes.Err != nil {
			t.Fatalf("CompleteSingleShot: %v", scRes.Err)
		}
		snap1 := budget.Snapshot()
		if snap1.LLMQueriesUsed != 1 || snap1.TokensUsed != 100 {
			t.Fatalf("after singlecall snapshot = %+v, want queries=1 tokens=100", snap1)
		}

		// 2. web_fetch auxiliary cheap-model call charges another 100 tokens (total 200 <= 250).
		sess.httpClient = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("example fetched body")),
				}, nil
			}),
		}
		wfRes := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "wf-1",
			Name:      "web_fetch",
			Type:      "function",
			Arguments: json.RawMessage(`{"url":"https://example.com/doc","question":"what is here?","intent":"Fetching test doc"}`),
		}, "")
		if wfRes.IsError {
			t.Fatalf("first web_fetch failed: %s", wfRes.Output)
		}
		snap2 := budget.Snapshot()
		if snap2.TokensUsed != 200 {
			t.Fatalf("after web_fetch snapshot = %+v, want tokens=200", snap2)
		}

		// 3. Exhaust remaining 50 tokens via another singlecall (100 tokens -> 300 > 250);
		// the following web_fetch must be refused BEFORE calling the LLM provider.
		scRes2 := sess.completeSingleShot(context.Background(), singlecall.Request{
			Prompt: "summarize item 2",
		})
		if scRes2.Err != nil {
			t.Fatalf("second CompleteSingleShot (fits pre-estimate): %v", scRes2.Err)
		}
		callsBeforeRefusal := providerCalls.Load()
		wfRefused := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "wf-2",
			Name:      "web_fetch",
			Type:      "function",
			Arguments: json.RawMessage(`{"url":"https://example.com/doc2","question":"what else?","intent":"Fetching doc 2"}`),
		}, "")
		if !wfRefused.IsError {
			t.Fatalf("expected second web_fetch to fail when RootCodeBudget exhausted, got output=%q", wfRefused.Output)
		}
		if providerCalls.Load() != callsBeforeRefusal {
			t.Fatalf("provider called %d -> %d times despite exhausted RootCodeBudget", callsBeforeRefusal, providerCalls.Load())
		}
	})

	t.Run("descendant compaction summarization charges RootCodeBudget from context", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		mkResp := func(req llm.Request) llm.Response {
			calls.Add(1)
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("## Progress\n- Key progress preserved"),
				Usage:    llm.Usage{InputTokens: 9_900, OutputTokens: 50, TotalTokens: 9_950},
			}
		}
		adapter := newFakeAdapter("openai", repeatRespFn(mkResp, 2)...)
		client := llm.NewClient()
		client.Register(adapter)
		prof := NewOpenAIProfile("gpt-5.2")
		cm := contextmgr.NewManager(prof, client, cheapmodel.New(client))
		cm.PreserveRecentTurns = 2

		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{
			MaxTokens: 10_000,
		})
		ctx := codemode.WithRootBudget(context.Background(), budget)

		turns := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("initial task details 1")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step one")),
			schema.NewTurn(schema.TurnUserInput, llm.User("follow up details 2")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step two")),
			schema.NewTurn(schema.TurnUserInput, llm.User("follow up details 3")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step three")),
		}
		noopEmit := func(events.EventKind, events.EventData) {}
		if ok := cm.ForceCompact(ctx, &turns, "", noopEmit); !ok {
			t.Fatal("first ForceCompact returned false, want true")
		}
		if got := budget.Snapshot().TokensUsed; got != 9_950 {
			t.Fatalf("TokensUsed after Summarize = %d, want 9950", got)
		}

		// Spend remaining budget, then verify a second Summarize is refused before provider call.
		rec, err := budget.ReserveModelTokens(50)
		if err != nil {
			t.Fatalf("ReserveModelTokens(50): %v", err)
		}
		rec(50)
		before := calls.Load()
		turns2 := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("initial task details 1")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step one")),
			schema.NewTurn(schema.TurnUserInput, llm.User("follow up details 2")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step two")),
			schema.NewTurn(schema.TurnUserInput, llm.User("follow up details 3")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step three")),
		}
		if ok := cm.ForceCompact(ctx, &turns2, "", noopEmit); ok {
			t.Fatal("expected ForceCompact to return false when RootCodeBudget exhausted")
		}
		if calls.Load() != before {
			t.Fatalf("summarizer called provider despite exhausted RootCodeBudget (%d -> %d)", before, calls.Load())
		}
	})

	t.Run("descendant outbound model call is hard-gated and discounts cached reads", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		cached := 100_000 // bills at 0.1x = 10_000, not 100_000
		mkResp := func(req llm.Request) llm.Response {
			calls.Add(1)
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID: "comm_1", Name: "communicate", Type: "function", Arguments: json.RawMessage(`{"message":"done"}`),
						},
					}},
				},
				Usage: llm.Usage{
					InputTokens:     9_900,
					OutputTokens:    100,
					CacheReadTokens: &cached,
					TotalTokens:     110_000,
				},
			}
		}
		adapter := newFakeAdapter("openai", repeatRespFn(mkResp, 2)...)
		client := llm.NewClient()
		client.Register(adapter)
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{
			MaxTokens: 20_000,
		})
		dir := t.TempDir()
		sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:                dir,
			CodeMode:                true,
			rootCodeBudget:          budget,
			rootCodeBudgetInherited: true,
			testOnly:                testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { sess.Close() })

		if _, err := sess.ProcessInput(context.Background(), "hello", nil); err != nil {
			t.Fatalf("first ProcessInput: %v", err)
		}
		// 9_900 uncached + 100 output + 10_000 (0.1x of 100_000 cache read) = 20_000.
		if got := budget.Snapshot().TokensUsed; got != 20_000 {
			t.Fatalf("TokensUsed after descendant ProcessInput = %d, want 20000", got)
		}

		before := calls.Load()
		if _, err := sess.ProcessInput(context.Background(), "second turn", nil); !errors.Is(err, codemode.ErrBudgetExceeded) {
			t.Fatalf("second descendant ProcessInput err = %v, want ErrBudgetExceeded", err)
		}
		if calls.Load() != before {
			t.Fatalf("descendant model called despite exhausted RootCodeBudget (%d -> %d)", before, calls.Load())
		}
	})

	t.Run("root session outer synthesis turn succeeds even after RootCodeBudget exhaustion", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		mkResp := func(req llm.Request) llm.Response {
			calls.Add(1)
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID: "comm_root", Name: "communicate", Type: "function", Arguments: json.RawMessage(`{"message":"synthesized"}`),
						},
					}},
				},
				Usage: llm.Usage{InputTokens: 400, OutputTokens: 100, TotalTokens: 500},
			}
		}
		adapter := newFakeAdapter("openai", mkResp)
		client := llm.NewClient()
		client.Register(adapter)
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{
			MaxTokens: 1_000,
		})
		// Exhaust the tree budget (as if child delegates spent all 1,000 tokens).
		rec, err := budget.ReserveModelTokens(1_000)
		if err != nil {
			t.Fatalf("ReserveModelTokens(1000): %v", err)
		}
		rec(1_000)

		dir := t.TempDir()
		rootSess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:                dir,
			CodeMode:                true,
			rootCodeBudget:          budget,
			rootCodeBudgetInherited: false,
			testOnly:                testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession root: %v", err)
		}
		t.Cleanup(func() { rootSess.Close() })

		if _, err := rootSess.ProcessInput(context.Background(), "synthesize results", nil); err != nil {
			t.Fatalf("root ProcessInput aborted after budget exhaustion: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("root model calls = %d, want 1", calls.Load())
		}
		if got := budget.Snapshot().TokensUsed; got != 1_500 {
			t.Fatalf("TokensUsed after root synthesis = %d, want 1500", got)
		}
		// Subsequent nested llm.query reservations must still be refused.
		if _, err := budget.ReserveLLMQuery(10); !errors.Is(err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("ReserveLLMQuery after exhaustion = %v, want ErrBudgetTokensExceeded", err)
		}
	})
}

func TestRunCode_ToolRegistrationAndExecution(t *testing.T) {
	t.Parallel()

	t.Run("run_code is omitted when CodeMode is true without CodeWorkerCommand or pool SpawnFn", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t, withConfig(SessionConfig{CodeMode: true}))
		if sess.reg.Get("run_code") != nil {
			t.Fatal("run_code must not be registered without CodeWorkerCommand or configured pool SpawnFn")
		}
	})

	t.Run("run_code registers with ReadOnly=false CodeForbidden=true and bridges tools, phase, llm, image, and settled jobs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		imgPath := filepath.Join(dir, "sample.png")
		var pngBuf bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		img.Set(0, 0, color.RGBA{R: 255, A: 255})
		if err := png.Encode(&pngBuf, img); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(imgPath, pngBuf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}

		adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("sub-lm result"),
				Usage:    llm.Usage{InputTokens: 30, OutputTokens: 20, TotalTokens: 50},
			}
		})
		client := llm.NewClient()
		client.Register(adapter)

		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "run-code-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker("run-code-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					callHost := func(reqID, method string, args any) codemodewire.HostResponsePayload {
						raw, _ := json.Marshal(args)
						hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, reqID, codemodewire.HostCallPayload{
							Method: method,
							Args:   raw,
						})
						_ = send(hc)
						rf, _ := fr.ReadFrame()
						var hr codemodewire.HostResponsePayload
						_ = codemodewire.DecodePayload(rf, &hr)
						return hr
					}

					// 1. Emit phase + log.
					callHost("hc_phase", "phase", map[string]any{"phase": "inspect"})
					callHost("hc_log", "log", map[string]any{"message": "reading image", "phase": "inspect"})

					// 2. Call read_file on PNG and attach via image(mediaRef).
					imgResp := callHost("hc_img_read", "tool", map[string]any{
						"name":  "read_file",
						"args":  map[string]any{"file_path": imgPath},
						"phase": "inspect",
					})
					var mediaDesc struct {
						MediaRef string `json:"mediaRef"` //nolint:tagliatelle // JS media descriptor contract is camelCase
					}
					_ = json.Unmarshal(imgResp.Result, &mediaDesc)
					callHost("hc_img_attach", "image", map[string]any{"mediaRef": mediaDesc.MediaRef})

					// 3. Call llm_query.
					callHost("hc_llm", "llm_query", map[string]any{
						"prompt": "classify sample",
						"intent": "Classifying sample",
						"phase":  "inspect",
					})

					// 4. Call custom terminal job_status tool to produce a settled job.
					callHost("hc_job", "tool", map[string]any{
						"name":  "job_status",
						"args":  map[string]any{"target": "job_done_1"},
						"phase": "inspect",
					})

					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:         true,
						ResultText: "cell complete",
						Manifest:   []codemodewire.ManifestEntry{{Name: "count", Type: "number", Preview: "1"}},
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			CodeMode:       true,
			codeWorkerPool: pool,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { sess.Close() })

		// Override job_status with a deterministic terminal job reply.
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "job_status",
				Description: "test job status",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"target": map[string]any{"type": "string"}},
				},
			},
			ReadOnly: true,
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				return tool.StateResult{
					Output: "completed",
					State: map[string]any{
						"job_id": "job_done_1",
						"status": string(jobstore.StatusCompleted),
					},
				}, nil
			},
		}); err != nil {
			t.Fatal(err)
		}

		regTool := sess.reg.Get("run_code")
		if regTool == nil {
			t.Fatal("expected run_code to be registered")
		}
		if regTool.ReadOnly || !regTool.CodeForbidden {
			t.Fatalf("run_code flags = {ReadOnly:%v CodeForbidden:%v}, want {false, true}", regTool.ReadOnly, regTool.CodeForbidden)
		}

		var activity []events.CodeCallActivityData
		var actMu sync.Mutex
		ctx, cancel := context.WithCancel(context.Background())
		evDone := make(chan struct{})
		go func() {
			defer close(evDone)
			for {
				select {
				case ev, ok := <-sess.Events():
					if !ok {
						return
					}
					if ev.Kind == events.EventCodeCallActivity {
						if d, ok := ev.Data.(events.CodeCallActivityData); ok {
							actMu.Lock()
							activity = append(activity, d)
							actMu.Unlock()
						}
					}
				case <-ctx.Done():
					return
				}
			}
		}()

		res := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "outer_rc_1",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"return 'cell complete'","intent":"Running integration cell"}`),
		}, "")
		cancel()
		<-evDone

		if res.IsError {
			t.Fatalf("run_code failed: %s", res.Output)
		}
		if res.CodeCallEvidence == nil {
			t.Fatal("expected non-nil CodeCallEvidence on run_code result")
		}
		if len(res.CodeCallEvidence.Phases) != 1 || res.CodeCallEvidence.Phases[0].Phase != "inspect" {
			t.Fatalf("Phases = %+v, want [inspect]", res.CodeCallEvidence.Phases)
		}
		if len(res.CodeCallEvidence.LLMCalls) != 1 || res.CodeCallEvidence.LLMCalls[0].TotalTokens != 50 {
			t.Fatalf("LLMCalls = %+v, want 1 call with 50 tokens", res.CodeCallEvidence.LLMCalls)
		}
		if len(res.ImageData) == 0 || res.ImageMediaType != "image/png" || res.ImageSourcePath != imgPath {
			t.Fatalf("forwarded image = {len:%d type:%q path:%q}, want png at %q", len(res.ImageData), res.ImageMediaType, res.ImageSourcePath, imgPath)
		}
		if settled := runCodeSettledJobIDs(res); len(settled) != 1 || settled[0] != "job_done_1" {
			t.Fatalf("runCodeSettledJobIDs = %v, want [job_done_1]; output=%q", settled, res.Output)
		}

		// Verify live phase event emitted.
		actMu.Lock()
		sawPhase := false
		for _, a := range activity {
			if a.Kind == "phase" && a.Phase == "inspect" {
				sawPhase = true
				break
			}
		}
		actMu.Unlock()
		if !sawPhase {
			t.Fatalf("expected EventCodeCallActivity kind=phase phase=inspect")
		}
	})

	t.Run("PrivateEvidence realm taint discards worker on exit without checkpointing", func(t *testing.T) {
		t.Parallel()
		var spawnCount atomic.Int32
		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "taint-session-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				spawnCount.Add(1)
				return spawnAgentTestCodeWorker("taint-session-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_priv", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"private_reader","args":{}}`),
					})
					_ = send(hc)
					_, _ = fr.ReadFrame()
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:                true,
						WorkspaceSnapshot: json.RawMessage(`{"schema_version":1,"bindings":[["k",1]]}`),
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		sess := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: "private_reader", Description: "private", Parameters: map[string]any{"type": "object"}},
			ReadOnly:   true,
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				return tool.StructuredResult{Output: "secret", Value: map[string]any{"v": 1}, PrivateEvidence: true}, nil
			},
		}); err != nil {
			t.Fatal(err)
		}

		res1 := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "rc-taint-1",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"await tools.private_reader()","intent":"Reading private data"}`),
		}, "")
		if res1.IsError {
			t.Fatalf("first cell failed: %s", res1.Output)
		}
		if res1.CodeCallEvidence != nil && res1.CodeCallEvidence.WorkspaceGenID != "" {
			t.Fatalf("tainted cell must not stage checkpoint, got WorkspaceGenID=%q", res1.CodeCallEvidence.WorkspaceGenID)
		}
		if pool.LiveWorkerCount() != 0 {
			t.Fatalf("LiveWorkerCount after tainted cell = %d, want 0 (worker discarded)", pool.LiveWorkerCount())
		}

		// Next cell must spawn a fresh worker (spawnCount == 2).
		_ = sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "rc-taint-2",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"await tools.private_reader()","intent":"Second read"}`),
		}, "")
		if got := spawnCount.Load(); got != 2 {
			t.Fatalf("spawnCount = %d, want 2 after tainted worker discard", got)
		}
	})

	t.Run("run_code clamps max_output_tokens=2_000_000 and respects session ToolOutputLimits", func(t *testing.T) {
		t.Parallel()
		bigOut := strings.Repeat("Q", 150<<10) // 150 KiB > 16_000*4 (64 KiB)
		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "outcap-session-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker("outcap-session-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    bigOut,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK: true,
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		sess := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		// 1. Model attempts to bypass cap with max_output_tokens=2_000_000.
		res1 := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "rc-clamp-1",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"text(big)","max_output_tokens":2000000,"intent":"Testing output token clamp"}`),
		}, "")
		if res1.IsError {
			t.Fatalf("clamped run_code failed: %s", res1.Output)
		}
		maxAllowed := codemode.MaxCellOutputTokens*4 + codemode.ManifestMaxChars + 256
		if len(res1.Output) > maxAllowed {
			t.Fatalf("run_code Output len = %d, want <= %d", len(res1.Output), maxAllowed)
		}
		if !strings.Contains(res1.Output, "artifact:") {
			t.Fatalf("expected clamped overflow to retain full output in artifactstore:\n%s", res1.Output[:min(len(res1.Output), 400)])
		}

		// 2. Smaller configured ToolOutputLimits["run_code"] cap is respected.
		sessTight := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			codeWorkerPool: pool,
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"run_code": {MaxChars: 1_024, Strategy: schema.TruncHeadTail},
			},
		}))
		res2 := sessTight.execTool(context.Background(), llm.ToolCallData{
			ID:        "rc-clamp-2",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"text(big)","max_output_tokens":4000,"intent":"Testing session ToolOutputLimit cap"}`),
		}, "")
		if res2.IsError {
			t.Fatalf("tight-limit run_code failed: %s", res2.Output)
		}
		if len(res2.Output) > 1_500 {
			t.Fatalf("tight-limit run_code Output len = %d, want bounded near 1024", len(res2.Output))
		}
		if !strings.Contains(res2.Output, "artifact:") {
			t.Fatalf("expected tight-limit overflow to retain full output in artifactstore:\n%s", res2.Output)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func repeatRespFn(fn func(llm.Request) llm.Response, n int) []func(llm.Request) llm.Response {
	out := make([]func(llm.Request) llm.Response, n)
	for i := range out {
		out[i] = fn
	}
	return out
}

func TestRunCode_ToolsShellSupportsTimeoutMS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{
		StateDir: dir,
		CodeMode: true,
	}))

	t.Run("code catalog Describe(shell) advertises timeout_ms", func(t *testing.T) {
		dts, err := sess.buildCodeCatalog().Describe("shell")
		if err != nil {
			t.Fatalf("Describe(shell): %v", err)
		}
		if !strings.Contains(dts, "timeout_ms") {
			t.Fatalf("Describe(shell) missing timeout_ms:\n%s", dts)
		}
	})

	t.Run("nested tools.shell accepts timeout_ms without schema error", func(t *testing.T) {
		out := sess.execNestedTool(context.Background(), context.Background(), "outer-sh-1", "cell-1", nil, NestedToolRequest{
			Tool: "shell",
			Args: json.RawMessage(`{"command":"echo timeout-ok","timeout_ms":5000,"intent":"Testing shell timeout_ms"}`),
		})
		if !out.OK {
			t.Fatalf("nested shell with timeout_ms failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		sv, ok := out.StructuredValue.(map[string]any)
		if !ok || !strings.Contains(fmt.Sprint(sv["output"]), "timeout-ok") {
			t.Fatalf("unexpected structured output: %#v", out.StructuredValue)
		}
		if _, hasStdout := sv["stdout"]; hasStdout {
			t.Fatalf("streaming shell should not fabricate stdout on combined stream: %#v", sv)
		}
		if _, hasStderr := sv["stderr"]; hasStderr {
			t.Fatalf("streaming shell should not fabricate stderr on combined stream: %#v", sv)
		}
	})

	t.Run("nested tools.shell enforces short timeout_ms and reports timed_out", func(t *testing.T) {
		start := time.Now()
		out := sess.execNestedTool(context.Background(), context.Background(), "outer-sh-2", "cell-1", nil, NestedToolRequest{
			Tool: "shell",
			Args: json.RawMessage(`{"command":"python3 -c 'import time; time.sleep(10)'","timeout_ms":200,"intent":"Testing short shell timeout enforcement"}`),
		})
		elapsed := time.Since(start)
		if elapsed > 5*time.Second {
			t.Fatalf("shell timeout_ms=200 took %v, want fast kill", elapsed)
		}
		sv, ok := out.StructuredValue.(map[string]any)
		if !ok || sv["timed_out"] != true {
			t.Fatalf("expected timed_out=true in structured output, got ok=%v code=%q msg=%q sv=%#v", out.OK, out.ErrorCode, out.ErrorMessage, out.StructuredValue)
		}
	})

	t.Run("nested tools.shell rejects invalid timeout_ms with validation error", func(t *testing.T) {
		for _, raw := range []string{
			`{"command":"echo hi","timeout_ms":-1,"intent":"Negative timeout"}`,
			`{"command":"echo hi","timeout_ms":"5000","intent":"String timeout"}`,
			`{"command":"echo hi","timeout_ms":0,"intent":"Zero timeout"}`,
		} {
			out := sess.execNestedTool(context.Background(), context.Background(), "outer-sh-bad", "cell-1", nil, NestedToolRequest{
				Tool: "shell",
				Args: json.RawMessage(raw),
			})
			if out.OK || out.ErrorCode != codeErrValidation {
				t.Fatalf("args=%s -> ok=%v code=%q msg=%q, want validation error", raw, out.OK, out.ErrorCode, out.ErrorMessage)
			}
		}
	})

	t.Run("nested tools.shell rejects embedded NUL byte with actionable escaping error", func(t *testing.T) {
		out := sess.execNestedTool(context.Background(), context.Background(), "outer-sh-nul", "cell-1", nil, NestedToolRequest{
			Tool: "shell",
			Args: json.RawMessage(`{"command":"python3 -c 'print(b\"\u0000\")'","intent":"Testing embedded NUL diagnostic"}`),
		})
		if out.OK {
			t.Fatalf("expected NUL-byte shell command to fail, got ok=%v sv=%#v", out.OK, out.StructuredValue)
		}
		if !strings.Contains(out.ErrorMessage, "NUL") || !strings.Contains(out.ErrorMessage, "String.raw") {
			t.Fatalf("NUL error = %q, want actionable NUL + String.raw diagnostic", out.ErrorMessage)
		}
	})
}

func TestRunCode_LLMQueryCacheAutoFastAndOneShotRepair(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	baseProfile := NewOpenAIProfile("gpt-5.2")
	_, wantFastModel := baseProfile.CheapModelRef()

	var (
		mu       sync.Mutex
		reqs     []llm.Request
		callNum  int
		holdGate = make(chan struct{})
	)
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			mu.Lock()
			reqs = append(reqs, req)
			n := len(reqs)
			callNum = n
			mu.Unlock()
			switch {
			case strings.Contains(req.Messages[len(req.Messages)-1].Text(), "DEDUP_PROMPT"):
				<-holdGate
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"mood":" POS. "}`),
					Usage:    llm.Usage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50},
				}, nil
			case strings.Contains(req.Messages[len(req.Messages)-1].Text(), "REPAIR_PROMPT"):
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"score":99}`),
					Usage:    llm.Usage{InputTokens: 20, OutputTokens: 5, TotalTokens: 25},
				}, nil
			default:
				// Repair follow-up sees validation error and returns valid JSON.
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"score":7}`),
					Usage:    llm.Usage{InputTokens: 30, OutputTokens: 6, TotalTokens: 36},
				}, nil
			}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(client, baseProfile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		CodeMode: true,
		testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	host := &sessionCodeBridgeHost{session: sess, outerTurnCtx: context.Background(), outerCallID: "outer-llm", cellID: "cell-llm"}

	simpleEnum := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mood": map[string]any{"type": "string", "enum": []any{"pos", "neg"}},
		},
		"required": []any{"mood"},
	}

	// 1. Two concurrent identical simple-schema calls share 1 outbound fast-tier request + lossless coercion.
	resCh := make(chan codemode.BridgeLLMResult, 2)
	for i := range 2 {
		go func(i int) {
			resCh <- host.LLMQuery(context.Background(), codemode.BridgeLLMRequest{
				QueryID: fmt.Sprintf("q-dedup-%d", i),
				Prompt:  "DEDUP_PROMPT",
				Schema:  simpleEnum,
			})
		}(i)
	}
	close(holdGate)
	r1, r2 := <-resCh, <-resCh
	if r1.Err != nil || r2.Err != nil {
		t.Fatalf("dedup errors: r1=%v r2=%v", r1.Err, r2.Err)
	}
	if m1, _ := r1.Data.(map[string]any); m1["mood"] != "pos" {
		t.Fatalf("r1.Data = %#v, want coerced {mood:pos}", r1.Data)
	}
	if m2, _ := r2.Data.(map[string]any); m2["mood"] != "pos" {
		t.Fatalf("r2.Data = %#v, want coerced {mood:pos}", r2.Data)
	}
	mu.Lock()
	afterDedup := len(reqs)
	firstModel := reqs[0].Model
	mu.Unlock()
	if afterDedup != 1 {
		t.Fatalf("outbound requests after concurrent dedup = %d, want 1", afterDedup)
	}
	if firstModel != wantFastModel {
		t.Fatalf("simple-schema auto-routed model = %q, want fast %q", firstModel, wantFastModel)
	}
	if snap := sess.rootCodeBudget.Snapshot(); snap.LLMQueriesUsed != 1 || snap.TokensUsed != 50 {
		t.Fatalf("RootCodeBudget after cache hit = %+v, want queries=1 tokens=50", snap)
	}

	// 2. cache:false bypasses the prompt cache.
	noCache := false
	rNoCache := host.LLMQuery(context.Background(), codemode.BridgeLLMRequest{
		QueryID: "q-nocache",
		Prompt:  "DEDUP_PROMPT",
		Schema:  simpleEnum,
		Cache:   &noCache,
	})
	if rNoCache.Err != nil {
		t.Fatalf("cache:false error: %v", rNoCache.Err)
	}
	mu.Lock()
	afterNoCache := len(reqs)
	mu.Unlock()
	if afterNoCache != 2 {
		t.Fatalf("outbound requests after cache:false = %d, want 2", afterNoCache)
	}

	// 3. Out-of-range reply triggers 1-shot tool-less repair and succeeds.
	scoreSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"score": map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
		},
		"required": []any{"score"},
	}
	rRepair := host.LLMQuery(context.Background(), codemode.BridgeLLMRequest{
		QueryID: "q-repair",
		Prompt:  "REPAIR_PROMPT",
		Schema:  scoreSchema,
	})
	if rRepair.Err != nil {
		t.Fatalf("1-shot repair error: %v", rRepair.Err)
	}
	if m, _ := rRepair.Data.(map[string]any); m["score"] != float64(7) {
		t.Fatalf("repaired Data = %#v, want {score:7}", rRepair.Data)
	}
	mu.Lock()
	finalCalls := callNum
	mu.Unlock()
	if finalCalls != 4 {
		t.Fatalf("total outbound calls = %d, want 4 (1 dedup + 1 nocache + 2 repair)", finalCalls)
	}
}

func TestSearchArtifactLines_BoundsEncodedResultUnderFrameLimit(t *testing.T) {
	t.Parallel()

	// 150 consecutive 4 KiB matching lines with contextLines=10 produces >10 MiB of
	// overlapping Before/After JSON when unbounded, exceeding the 4 MiB wire frame cap.
	var logBuf strings.Builder
	pad := strings.Repeat("x", 4000)
	for i := range 150 {
		fmt.Fprintf(&logBuf, "ERR line=%03d %s\n", i+1, pad)
	}
	re := regexp.MustCompile(`^ERR `)
	matches, truncated, err := searchArtifactLines(strings.NewReader(logBuf.String()), re, 150, 10)
	if err != nil {
		t.Fatalf("searchArtifactLines: %v", err)
	}
	if !truncated {
		t.Fatalf("expected truncated=true when overlapping context exceeds encoded budget (got %d matches)", len(matches))
	}
	if len(matches) == 0 {
		t.Fatal("expected at least one match to fit within encoded budget")
	}
	raw, err := json.Marshal(map[string]any{
		"matches":   matches,
		"truncated": truncated,
	})
	if err != nil {
		t.Fatalf("marshal search result: %v", err)
	}
	if len(raw) >= codemodewire.MaxFrameBytes {
		t.Fatalf("encoded search result = %d bytes, want < %d (MaxFrameBytes)", len(raw), codemodewire.MaxFrameBytes)
	}
	frame, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, 1, 1, "req-art-search", codemodewire.HostResponsePayload{
		OK:     true,
		Result: raw,
	})
	if err != nil {
		t.Fatalf("NewFrame(host_response): %v", err)
	}
	var wire bytes.Buffer
	if err := codemodewire.WriteFrame(&wire, frame); err != nil {
		t.Fatalf("WriteFrame(host_response) rejected search result: %v (payload=%d bytes)", err, len(raw))
	}
}

func TestReadArtifactLineWindowAndGrep_BoundEncodedResultUnderFrameLimit(t *testing.T) {
	t.Parallel()

	// 1. artifacts.lines: lines whose JSON encoding exceeds 4 MiB must stop before
	// overflowing and report eof=false so the caller can continue from startLine+len(lines).
	t.Run("readArtifactLineWindow bounds encoded JSON under MaxFrameBytes", func(t *testing.T) {
		t.Parallel()
		// 12 lines of 300 KiB quotes -> raw 3.6 MiB, JSON-escaped >7.2 MiB!
		var buf strings.Builder
		quotedLine := strings.Repeat(`"`, 300*1024)
		for range 12 {
			buf.WriteString(quotedLine)
			buf.WriteByte('\n')
		}
		lines, total, eof, err := readArtifactLineWindow(strings.NewReader(buf.String()), 1, 12)
		if err != nil {
			t.Fatalf("readArtifactLineWindow: %v", err)
		}
		if total != 12 {
			t.Fatalf("totalLines = %d, want 12", total)
		}
		if eof {
			t.Fatalf("expected eof=false when lines are bounded by encoded size (got %d/%d lines)", len(lines), total)
		}
		if len(lines) == 0 {
			t.Fatal("expected at least one line to fit")
		}
		raw, err := json.Marshal(map[string]any{
			"lines":      lines,
			"startLine":  1,
			"totalLines": total,
			"eof":        eof,
		})
		if err != nil {
			t.Fatalf("marshal lines result: %v", err)
		}
		if len(raw) >= codemodewire.MaxFrameBytes {
			t.Fatalf("encoded lines result = %d bytes, want < %d", len(raw), codemodewire.MaxFrameBytes)
		}
	})

	// 2. tools.grep: several megabytes of matching rows must be bounded under 4 MiB
	// with truncated=true and an artifactRef recovery handle on the nested bridge result.
	t.Run("execFileGrep bounds structured matches under MaxFrameBytes with truncated=true", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		logPath := filepath.Join(dir, "huge.log")
		var sb strings.Builder
		pad := strings.Repeat("x", 20*1024)
		for i := range 250 {
			fmt.Fprintf(&sb, "HIT_%03d %s\n", i, pad)
		}
		if err := os.WriteFile(logPath, []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		env := execenv.NewLocalExecutionEnvironment(dir)
		sess := newSession(t, withEnv(env))
		out := sess.execNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-grep-big", "cell-grep-big", nil, NestedToolRequest{
			CallID: "inner-grep-big",
			Tool:   "grep",
			Args:   json.RawMessage(`{"pattern":"HIT_","max_results":250,"intent":"Grepping large log"}`),
		})
		if !out.OK {
			t.Fatalf("nested grep failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		sv, ok := out.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep StructuredValue = %T, want map[string]any", out.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
		if out.ArtifactRef == "" {
			t.Fatalf("expected non-empty ArtifactRef when grep output is truncated")
		}
		raw, err := json.Marshal(attachArtifactRefToStructuredValue(sv, out.ArtifactRef))
		if err != nil {
			t.Fatalf("marshal grep result: %v", err)
		}
		if len(raw) >= codemodewire.MaxFrameBytes {
			t.Fatalf("encoded grep result = %d bytes, want < %d", len(raw), codemodewire.MaxFrameBytes)
		}
	})
}

func TestArtifactsRead_PreservesMultibyteUTF8AcrossPageBoundaries(t *testing.T) {
	t.Parallel()

	sess := newSession(t)
	want := "alpha-🚀-β-🎉-omega"
	ref, err := sess.artifactStore.Put([]byte(want))
	if err != nil {
		t.Fatalf("Put artifact: %v", err)
	}
	host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-utf8", "cell-utf8", nil)

	for _, pageSize := range []int{7, 2} {
		t.Run(fmt.Sprintf("maxBytes=%d", pageSize), func(t *testing.T) {
			var rebuilt strings.Builder
			var offset int64
			for range 64 {
				raw, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
					Op:          "read",
					Ref:         ref,
					OffsetBytes: offset,
					MaxBytes:    pageSize,
				})
				if err != nil {
					t.Fatalf("ArtifactOp(read offset=%d): %v", offset, err)
				}
				m := raw.(map[string]any)
				chunk := m["data"].(string)
				bytesRead := m["bytesRead"].(int)
				eof := m["eof"].(bool)
				if !utf8.ValidString(chunk) || strings.ContainsRune(chunk, utf8.RuneError) {
					t.Fatalf("page at offset=%d corrupted UTF-8: %q", offset, chunk)
				}
				if bytesRead <= 0 && !eof {
					t.Fatalf("page at offset=%d made zero progress (bytesRead=%d eof=%v)", offset, bytesRead, eof)
				}
				rebuilt.WriteString(chunk)
				offset += int64(bytesRead)
				if eof {
					break
				}
			}
			if rebuilt.String() != want {
				t.Fatalf("rebuilt = %q, want exact %q", rebuilt.String(), want)
			}
		})
	}
}
