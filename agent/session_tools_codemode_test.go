package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func spawnAgentTestCodeWorker(buildID string, script func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error)) *execenv.PipeHandle {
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

	// A goroutine has no worker PID. A positive PID would probe an unrelated host process.
	return &execenv.PipeHandle{
		Stdin:  hostToWorkerW,
		Stdout: workerToHostR,
		Stderr: stderrR,
		Wait: func() (int, error) {
			<-exited
			return 0, nil
		},
		Kill: kill,
	}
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

	t.Run("run_code registers with ReadOnly=false and emits phase and log activity events", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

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

					callHost("hc_phase", "phase", map[string]any{"phase": "inspect"})
					callHost("hc_log", "log", map[string]any{"message": "checking workspace", "phase": "inspect"})

					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:                true,
						ResultText:        "cell complete",
						WorkspaceSnapshot: json.RawMessage(`{"schema_version":1,"bindings":[["count",1]]}`),
						Manifest:          []codemodewire.ManifestEntry{{Name: "count", Type: "number", Preview: "1"}},
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		sess := newSession(t, withConfig(SessionConfig{
			StateDir:       dir,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))

		regTool := sess.reg.Get("run_code")
		if regTool == nil {
			t.Fatal("expected run_code to be registered")
		}
		if regTool.ReadOnly {
			t.Fatalf("run_code ReadOnly = true, want false")
		}

		res := sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "outer_rc_1",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"await phase('inspect'); return 'cell complete';","intent":"Running integration cell"}`),
		}, "")

		if res.IsError {
			t.Fatalf("run_code failed: %s", res.Output)
		}
		if res.CodeCallEvidence == nil {
			t.Fatal("expected non-nil CodeCallEvidence on run_code result")
		}
		if len(res.CodeCallEvidence.Phases) != 1 || res.CodeCallEvidence.Phases[0].Phase != "inspect" {
			t.Fatalf("Phases = %+v, want [inspect]", res.CodeCallEvidence.Phases)
		}
		if res.CodeCallEvidence.WorkspaceGenID == "" {
			t.Fatal("expected staged WorkspaceGenID on CodeCallEvidence")
		}

		// Drain buffered events synchronously now that execTool has returned so
		// event collection never races with context cancellation.
		sawPhase, sawLog := false, false
		for {
			select {
			case ev, ok := <-sess.Events():
				if !ok {
					goto doneDrain
				}
				if ev.Kind == events.EventCodeCallActivity {
					if d, ok := ev.Data.(events.CodeCallActivityData); ok {
						if d.Kind == "phase" && d.Phase == "inspect" {
							sawPhase = true
						}
						if d.Kind == "log" && d.Intent == "checking workspace" {
							sawLog = true
						}
					}
				}
			default:
				goto doneDrain
			}
		}
	doneDrain:
		if !sawPhase || !sawLog {
			t.Fatalf("expected phase and log EventCodeCallActivity events, got sawPhase=%v sawLog=%v", sawPhase, sawLog)
		}
	})

	t.Run("run_code clamps max_output_tokens=2_000_000 and respects session ToolOutputLimits", func(t *testing.T) {
		t.Parallel()
		textOutputPool := func(buildID, output string) *codemode.WorkerPool {
			return codemode.NewWorkerPool(codemode.PoolConfig{
				MaxActiveCPU:   2,
				MaxLiveWorkers: 2,
				BuildID:        buildID,
				SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
					return spawnAgentTestCodeWorker(buildID, func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
						out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
							Channel: "text",
							Data:    output,
						})
						_ = send(out)
						done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
						_ = send(done)
					}), nil
				},
			})
		}

		bigOut := strings.Repeat("Q", 150<<10) // 150 KiB > 16_000*4 (64 KiB)
		pool := textOutputPool("outcap-session-test", bigOut)
		defer pool.Close()

		sess := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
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
		// Verify TOOL_CALL_END published the REAL retained artifact (not an empty
		// duplicate) and no second footer blew past ToolOutputLimits["run_code"].
		if len(res2.Output) > 1_024 {
			t.Fatalf("tight-limit res2.Output len = %d > 1024 (duplicate footer appended?):\n%s", len(res2.Output), res2.Output)
		}
		var tightOutputRef string
	drainTight:
		for {
			select {
			case ev := <-sessTight.Events():
				if ev.Kind == events.EventToolCallEnd {
					if d, ok := ev.Data.(events.ToolCallEndData); ok && d.CallID == "rc-clamp-2" {
						tightOutputRef = d.OutputRef
					}
				}
			default:
				break drainTight
			}
		}
		if tightOutputRef == "" {
			t.Fatal("expected TOOL_CALL_END.OutputRef to carry retained artifact ref")
		}
		af, err := sessTight.artifactStore.Open(tightOutputRef)
		if err != nil {
			t.Fatalf("artifactStore.Open(%q): %v", tightOutputRef, err)
		}
		stored, err := io.ReadAll(af)
		_ = af.Close()
		if err != nil {
			t.Fatalf("ReadAll(%q): %v", tightOutputRef, err)
		}
		if string(stored) != res2.FullOutput || len(stored) != len(bigOut) {
			t.Fatalf("retained artifact at OutputRef %q len = %d, want FullOutput len %d", tightOutputRef, len(stored), len(bigOut))
		}

		// 3. Configured MaxLines and Strategy on ToolOutputLimits["run_code"] are enforced.
		var reportLines []string
		for i := 1; i <= 30; i++ {
			reportLines = append(reportLines, fmt.Sprintf("row-%02d", i))
		}
		thirtyLines := strings.Join(reportLines, "\n")
		linePool := textOutputPool("line-limit-test", thirtyLines)
		defer linePool.Close()

		sessLines := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			codeWorkerPool: linePool,
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"run_code": {MaxChars: 16_000, MaxLines: 10, Strategy: schema.TruncHeadTail},
			},
		}))
		resLines := sessLines.execTool(context.Background(), llm.ToolCallData{
			ID:        "rc-lines-1",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"print(report)","intent":"Testing line limit"}`),
		}, "")
		if resLines.IsError {
			t.Fatalf("line-limited run_code failed: %s", resLines.Output)
		}
		if !resLines.Truncated || resLines.TruncatedBy != tool.TruncatedByLines {
			t.Fatalf("line-limited result = (Truncated=%v, TruncatedBy=%q), want (true, %q); output=%q", resLines.Truncated, resLines.TruncatedBy, tool.TruncatedByLines, resLines.Output)
		}
		if strings.Contains(resLines.Output, "row-15") {
			t.Fatalf("line-limited output did not omit middle line row-15:\n%s", resLines.Output)
		}
		if !strings.Contains(resLines.Output, "artifact:") {
			t.Fatalf("line-limited output did not retain full output artifact:\n%s", resLines.Output)
		}

		// 4. Configured TruncTail strategy preserves tail and omits head.
		tailText := "HEAD_SENTINEL_" + strings.Repeat("x", 400) + "_TAIL_SENTINEL"
		tailPool := textOutputPool("tail-strategy-test", tailText)
		defer tailPool.Close()

		sessTail := newSession(t, withConfig(SessionConfig{
			CodeMode:       true,
			codeWorkerPool: tailPool,
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"run_code": {MaxChars: 240, Strategy: schema.TruncTail},
			},
		}))
		resTail := sessTail.execTool(context.Background(), llm.ToolCallData{
			ID:        "rc-tail-1",
			Name:      "run_code",
			Type:      "function",
			Arguments: json.RawMessage(`{"code":"print(tailText)","intent":"Testing tail truncation strategy"}`),
		}, "")
		if resTail.IsError {
			t.Fatalf("tail-limited run_code failed: %s", resTail.Output)
		}
		if len(resTail.Output) > 240 {
			t.Fatalf("TruncTail resTail.Output len = %d > MaxChars 240:\n%s", len(resTail.Output), resTail.Output)
		}
		if strings.Contains(resTail.Output, "HEAD_SENTINEL") || !strings.Contains(resTail.Output, "TAIL_SENTINEL") {
			t.Fatalf("TruncTail output should drop HEAD_SENTINEL and preserve TAIL_SENTINEL:\n%s", resTail.Output)
		}
		if !strings.Contains(resTail.Output, "artifact:") {
			t.Fatalf("TruncTail output did not retain full output artifact:\n%s", resTail.Output)
		}
	})

	t.Run("restore applies explicit CodeMode override and preserves saved CodeMode when nil", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		pool, _ := newSessionCodeWorkerPoolForTest(t)

		// Saved session created without CodeMode.
		const preCodeID = "02wMz5Txv1C3Hut0M8GCeA"
		metaOff := schema.SessionMeta{
			ID:        preCodeID,
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    schema.ConfigSnapshot{CodeMode: false},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}
		if err := schema.SaveSessionMeta(stateDir, metaOff); err != nil {
			t.Fatalf("SaveSessionMeta(off): %v", err)
		}

		enable := true
		restoredOn, err := RestoreSessionFromMetaWithConfig(
			newArtifactTestClient(),
			NewOpenAIProfile("gpt-5.2"),
			execenv.NewLocalExecutionEnvironment(workDir),
			metaOff,
			RestoreSessionConfig{
				StateDir:       stateDir,
				CodeMode:       &enable,
				codeWorkerPool: pool,
				testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			},
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig(enable): %v", err)
		}
		defer restoredOn.Close()
		if restoredOn.reg.Get("run_code") == nil {
			t.Fatal("expected run_code registered when restoring a non-CodeMode session with explicit CodeMode=true")
		}

		// Saved session with CodeMode=true restored with CodeMode=nil keeps run_code.
		const savedOnID = "02wMz5Txv1C3Hut0M8GCeB"
		metaOn := schema.SessionMeta{
			ID:        savedOnID,
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    schema.ConfigSnapshot{CodeMode: true},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}
		if err := schema.SaveSessionMeta(stateDir, metaOn); err != nil {
			t.Fatalf("SaveSessionMeta(on): %v", err)
		}
		pool2, _ := newSessionCodeWorkerPoolForTest(t)
		restoredKeep, err := RestoreSessionFromMetaWithConfig(
			newArtifactTestClient(),
			NewOpenAIProfile("gpt-5.2"),
			execenv.NewLocalExecutionEnvironment(workDir),
			metaOn,
			RestoreSessionConfig{
				StateDir:       stateDir,
				codeWorkerPool: pool2,
				testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			},
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig(keep): %v", err)
		}
		defer restoredKeep.Close()
		if restoredKeep.reg.Get("run_code") == nil {
			t.Fatal("expected run_code preserved when restoring a CodeMode=true session with CodeMode=nil")
		}
	})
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

		hookSess, _ := intg_hookSession(t, `{
			"hooks": {
				"PreToolUse": [
					{"matcher": "read_transcript", "hooks": [{"type": "command", "command": "echo '{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"updatedInput\":{\"transcript_ref\":\"`+ref2+`\"}}}'"}]}
				]
			}
		}`)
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

	t.Run("artifacts.* correlates PreToolUse, PostToolUse, CodeCallActivity, and CodeCallEvidence on frame ReqID", func(t *testing.T) {
		t.Parallel()
		hookLogPath := filepath.Join(t.TempDir(), "art-hook-ids.log")
		hookCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); open(%q,"a").write(d.get("hook_event_name","")+"="+d.get("tool_use_id","")+"\n")'`, hookLogPath)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{"matcher": "read_transcript", "hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
				"PostToolUse": []any{
					map[string]any{"matcher": "read_transcript", "hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		corrSess, _ := intg_hookSession(t, string(cfgJSON))
		corrRef, err := corrSess.artifactStore.Put([]byte("artifact correlation payload"))
		if err != nil {
			t.Fatalf("Put corrRef: %v", err)
		}

		const wantReqID = "art_req_corr_1"
		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			raw, _ := json.Marshal(map[string]any{"op": "read", "ref": corrRef})
			hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, wantReqID, codemodewire.HostCallPayload{
				Method: "artifact",
				Args:   raw,
			})
			_ = send(hc)
			_, _ = fr.ReadFrame()
			done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{OK: true})
			_ = send(done)
		})
		defer pool.Close()

		lease, err := pool.AcquireWithInit(tripwireCtx(t), "sess-art-corr", nil)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		corrHost := corrSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-corr", "cell-art-corr", nil)
		cellRes := codemode.ExecuteCell(tripwireCtx(t), codemode.CellRequest{
			CellID:      "cell-art-corr",
			OuterCallID: "outer-art-corr",
			CellGen:     1,
			Code:        "return 1",
			Lease:       lease,
			Host:        corrHost,
			Catalog:     corrSess.buildCodeCatalog(),
		})
		if !cellRes.OK {
			t.Fatalf("ExecuteCell failed: %s", cellRes.Output)
		}
		if len(cellRes.Evidence.ToolCalls) != 1 || cellRes.Evidence.ToolCalls[0].CallID != wantReqID {
			t.Fatalf("Evidence.ToolCalls = %+v, want 1 record with CallID=%q", cellRes.Evidence.ToolCalls, wantReqID)
		}
		var gotActIDs []string
	drainCorrEvents:
		for {
			select {
			case ev, ok := <-corrSess.Events():
				if !ok {
					break drainCorrEvents
				}
				if ev.Kind == events.EventCodeCallActivity {
					if data, ok := ev.Data.(events.CodeCallActivityData); ok && data.Name == "read_transcript" {
						gotActIDs = append(gotActIDs, data.InnerCallID)
					}
				}
			default:
				break drainCorrEvents
			}
		}
		if len(gotActIDs) != 2 || gotActIDs[0] != wantReqID || gotActIDs[1] != wantReqID {
			t.Fatalf("CodeCallActivity InnerCallIDs = %v, want [%q %q]", gotActIDs, wantReqID, wantReqID)
		}
		logBytes, err := os.ReadFile(hookLogPath)
		if err != nil {
			t.Fatalf("read hook log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
		if len(lines) != 2 || lines[0] != "PreToolUse="+wantReqID || lines[1] != "PostToolUse="+wantReqID {
			t.Fatalf("hook tool_use_id log = %v, want [PreToolUse=%s PostToolUse=%s]", lines, wantReqID, wantReqID)
		}
	})

	t.Run("PreToolUse offset_bytes restricts artifacts.search with artifact-relative positions and rejects unsupported rewrites", func(t *testing.T) {
		t.Parallel()
		const (
			preamble = "PREAMBLE_HIT\nPREAMBLE_CTX\n"
			body     = "body_before\nBODY_HIT\nbody_after\n"
		)
		full := preamble + body
		skipOffset := len(preamble)

		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks": []any{
							map[string]any{
								"type":    "command",
								"command": fmt.Sprintf(`echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"offset_bytes":%d}}}'`, skipOffset),
							},
						},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		artRef, err := hookSess.artifactStore.Put([]byte(full))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		hookHost := hookSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-off", "cell-art-off", nil)

		searchRaw, err := hookHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:           "search",
			Ref:          artRef,
			Pattern:      "HIT",
			ContextLines: 1,
		})
		if err != nil {
			t.Fatalf("artifacts.search with hook offset_bytes: %v", err)
		}
		b, _ := json.Marshal(searchRaw)
		var decoded struct {
			Matches []artifactSearchMatch `json:"matches"`
		}
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatalf("unmarshal search result: %v", err)
		}
		wantByteOffset := int64(len(preamble) + len("body_before\n"))
		if len(decoded.Matches) != 1 || decoded.Matches[0].Text != "BODY_HIT" || decoded.Matches[0].Line != 4 || decoded.Matches[0].ByteOffset != wantByteOffset {
			t.Fatalf("search matches with hook offset_bytes = %+v, want 1 match BODY_HIT at line 4 byteOffset %d", decoded.Matches, wantByteOffset)
		}
		if len(decoded.Matches[0].Before) != 1 || decoded.Matches[0].Before[0] != "body_before" {
			t.Fatalf("search before context = %v, want [body_before] without preamble", decoded.Matches[0].Before)
		}

		// Rewriting offset_bytes on an operation that cannot honor byte offsets (lines) must fail with validation error.
		_, linesErr := hookHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:        "lines",
			Ref:       artRef,
			StartLine: 1,
			Count:     5,
		})
		var artErr *codemode.ArtifactHostError
		if !errors.As(linesErr, &artErr) || artErr.Code != codeErrValidation {
			t.Fatalf("artifacts.lines with hook offset_bytes err = %v, want ArtifactHostError(code=%q)", linesErr, codeErrValidation)
		}

		// Searches without an offset still start at byte zero and see both matches.
		plainSess := newSession(t)
		plainRef, err := plainSess.artifactStore.Put([]byte(full))
		if err != nil {
			t.Fatalf("Put plain artifact: %v", err)
		}
		plainHost := plainSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-plain", "cell-art-plain", nil)
		plainRaw, err := plainHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:      "search",
			Ref:     plainRef,
			Pattern: "HIT",
		})
		if err != nil {
			t.Fatalf("plain search: %v", err)
		}
		pb, _ := json.Marshal(plainRaw)
		var plainDecoded struct {
			Matches []artifactSearchMatch `json:"matches"`
		}
		if err := json.Unmarshal(pb, &plainDecoded); err != nil {
			t.Fatalf("unmarshal plain search: %v", err)
		}
		if len(plainDecoded.Matches) != 2 || plainDecoded.Matches[0].Line != 1 || plainDecoded.Matches[0].ByteOffset != 0 {
			t.Fatalf("plain search matches = %+v, want 2 matches starting at line 1 byteOffset 0", plainDecoded.Matches)
		}
	})

	t.Run("ArtifactOp cancels execArtifactReadOp promptly when cell context cancels after admission", func(t *testing.T) {
		t.Parallel()
		sigDir := t.TempDir()
		readyFile := filepath.Join(sigDir, "hook-ready")
		goFile := filepath.Join(sigDir, "hook-go")
		// PreToolUse hook signals readyFile, waits for the test to cancel ctx and write goFile, then allows the call.
		hookCmd := fmt.Sprintf(`python3 -c 'import os,time; open(%q,"w").close(); [time.sleep(0.005) for _ in iter(lambda: not os.path.exists(%q), False)]'`, readyFile, goFile)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": hookCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		cancelSess, _ := intg_hookSession(t, string(cfgJSON))
		bigArt := strings.Repeat("no match on this line\n", 10000)
		artRef, err := cancelSess.artifactStore.Put([]byte(bigArt))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		cancelHost := cancelSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-cancel", "cell-art-cancel", nil)

		callCtx, cancelCall := context.WithCancel(tripwireCtx(t))
		defer cancelCall()
		go func() {
			testwait.Until(t, "PreToolUse hook reaches cancel point", func() bool {
				_, statErr := os.Stat(readyFile)
				return statErr == nil
			})
			cancelCall()
			_ = os.WriteFile(goFile, []byte("ok"), 0o644)
		}()

		_, opErr := cancelHost.ArtifactOp(callCtx, codemode.BridgeArtifactRequest{
			Op:      "search",
			Ref:     artRef,
			Pattern: "ABSENT_PATTERN",
		})
		var artErr *codemode.ArtifactHostError
		if !errors.As(opErr, &artErr) || artErr.Code != codeErrCanceled {
			t.Fatalf("ArtifactOp(search) after context cancel = %v, want ArtifactHostError(code=%q)", opErr, codeErrCanceled)
		}

		// Also verify mid-scan cancellation aborts searchArtifactLines, countReaderLines,
		// and readArtifactLineWindow promptly after bounded reads without scanning to EOF.
		type cancelingChunkReader struct {
			reads  int
			cancel context.CancelFunc
			chunk  []byte
		}
		makeCancelingReader := func(cancel context.CancelFunc) (*cancelingChunkReader, io.Reader) {
			cr := &cancelingChunkReader{
				cancel: cancel,
				chunk:  bytes.Repeat([]byte("absent line payload\n"), 2048),
			}
			return cr, artifactTestReaderFunc(func(p []byte) (int, error) {
				cr.reads++
				if cr.reads == 3 {
					cr.cancel()
				}
				if cr.reads > 20 {
					return 0, errors.New("scan did not abort promptly on context cancellation")
				}
				n := copy(p, cr.chunk)
				return n, nil
			})
		}

		sCtx, sCancel := context.WithCancel(tripwireCtx(t))
		sReads := 0
		sChunk := bytes.Repeat([]byte("absent line payload\n"), 800)
		sSrc := ctxSearchSource{
			ctx: sCtx,
			src: artifactTestSearchSourceFunc(func(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
				sReads++
				if sReads == 3 {
					sCancel()
				}
				if sReads > 20 {
					return jobstore.OutputWindowSnapshot{}, errors.New("search did not abort promptly on context cancellation")
				}
				take := min(maxBytes, len(sChunk))
				return jobstore.OutputWindowSnapshot{
					Start:      offset,
					End:        offset + int64(take),
					TotalBytes: 1 << 30,
					Content:    sChunk[:take],
					Truncated:  true,
				}, nil
			}),
		}
		if _, err := retainedoutput.Search(sSrc, retainedoutput.SearchOptions{Ctx: sCtx, Regexp: regexp.MustCompile("ABSENT")}); !errors.Is(err, context.Canceled) {
			t.Fatalf("retainedoutput.Search mid-scan cancel err = %v (reads=%d), want context.Canceled", err, sReads)
		}

		cCtx, cCancel := context.WithCancel(tripwireCtx(t))
		cCR, cR := makeCancelingReader(cCancel)
		if _, err := countReaderLines(cCtx, cR); !errors.Is(err, context.Canceled) {
			t.Fatalf("countReaderLines mid-scan cancel err = %v (reads=%d), want context.Canceled", err, cCR.reads)
		}

		lCtx, lCancel := context.WithCancel(tripwireCtx(t))
		lCR, lR := makeCancelingReader(lCancel)
		if _, _, _, _, err := readArtifactLineWindow(lCtx, lR, 1, 100000); !errors.Is(err, context.Canceled) {
			t.Fatalf("readArtifactLineWindow mid-scan cancel err = %v (reads=%d), want context.Canceled", err, lCR.reads)
		}
	})

	t.Run("artifacts.read holds FIFO read slot through PostToolUse so queued tools.write_file stays fenced when hook stops turn", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		sigDir := t.TempDir()
		readyFile := filepath.Join(sigDir, "post-hook-ready")
		proceedFile := filepath.Join(sigDir, "post-hook-proceed")
		targetFile := filepath.Join(workDir, "fenced-write.txt")

		hookCmd := fmt.Sprintf(`python3 -c 'import json,os,time; open(%q,"w").close(); [time.sleep(0.005) for _ in iter(lambda: not os.path.exists(%q), False)]; print(json.dumps({"continue":False,"stopReason":"stop before queued write"}))'`, readyFile, proceedFile)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": hookCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		fenceSess, _ := intg_hookSession(t, string(cfgJSON))
		fenceSess.env = execenv.NewLocalExecutionEnvironment(workDir)
		artRef, err := fenceSess.artifactStore.Put([]byte("artifact content to inspect"))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}

		writeArgs, _ := json.Marshal(map[string]any{
			"name": "write_file",
			"args": map[string]any{
				"file_path": targetFile,
				"content":   "MUST_NOT_REACH_DISK",
				"intent":    "Queued write after artifact read",
			},
		})
		artArgs, _ := json.Marshal(map[string]any{
			"op":  "read",
			"ref": artRef,
		})

		pool := newTestCodeWorkerPoolStub(t, func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
			hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, "hc_art_1", codemodewire.HostCallPayload{
				Method: "artifact",
				Args:   artArgs,
			})
			hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, evalFrame.CellGen, "hc_write_2", codemodewire.HostCallPayload{
				Method: "tool",
				Args:   writeArgs,
			})
			_ = send(hc1)
			_ = send(hc2)
			for {
				rf, rErr := fr.ReadFrame()
				if rErr != nil {
					return
				}
				if rf.Type == codemodewire.FrameCancelCell {
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, evalFrame.CellGen, evalFrame.ReqID, codemodewire.CellDonePayload{
						OK:        false,
						ErrorCode: "hook_stopped",
						Error:     "canceled by post-tool hook",
					})
					_ = send(done)
					return
				}
			}
		})
		defer pool.Close()

		lease, err := pool.AcquireWithInit(tripwireCtx(t), "sess-art-fifo", nil)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Discard()

		go func() {
			testwait.Until(t, "PostToolUse hook enters decision gate", func() bool {
				_, statErr := os.Stat(readyFile)
				return statErr == nil
			})
			_ = os.WriteFile(proceedFile, []byte("go"), 0o644)
		}()

		host := fenceSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-fifo", "cell-art-fifo", &codemode.NestedCallScheduler{})
		cellRes := codemode.ExecuteCell(tripwireCtx(t), codemode.CellRequest{
			CellID:      "cell-art-fifo",
			OuterCallID: "outer-art-fifo",
			CellGen:     1,
			Code:        "await Promise.all([artifacts.read(...), tools.write_file(...)])",
			Lease:       lease,
			Host:        host,
			Catalog:     fenceSess.buildCodeCatalog(),
		})
		if cellRes.OK || !cellRes.HookStopped {
			t.Fatalf("ExecuteCell = {OK:%v HookStopped:%v ErrorCode:%q}, want OK=false HookStopped=true", cellRes.OK, cellRes.HookStopped, cellRes.ErrorCode)
		}
		if _, statErr := os.Stat(targetFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("queued tools.write_file bypassed artifacts.read FIFO read slot and wrote %s (stat=%v)", targetFile, statErr)
		}
	})

	t.Run("PreToolUse output_match rewrite overrides ignoreCase and sees effective pattern", func(t *testing.T) {
		t.Parallel()
		seenPath := filepath.Join(t.TempDir(), "seen-pattern.txt")
		hookCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); open(%q,"w").write(str(d.get("tool_input",{}).get("output_match",""))); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"output_match":"^ERROR"}}}))'`, seenPath)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": hookCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		artRef, err := hookSess.artifactStore.Put([]byte("ERROR upper\nerror lower\n"))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		hookHost := hookSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-ic", "cell-art-ic", nil)

		raw, err := hookHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:         "search",
			Ref:        artRef,
			Pattern:    "error",
			IgnoreCase: true,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(search): %v", err)
		}
		seenBytes, err := os.ReadFile(seenPath)
		if err != nil {
			t.Fatalf("read seen pattern: %v", err)
		}
		if string(seenBytes) != "(?i)error" {
			t.Fatalf("PreToolUse saw output_match=%q, want (?i)error", string(seenBytes))
		}
		b, _ := json.Marshal(raw)
		var decoded struct {
			Matches []artifactSearchMatch `json:"matches"`
		}
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatalf("unmarshal search result: %v", err)
		}
		if len(decoded.Matches) != 1 || decoded.Matches[0].Text != "ERROR upper" {
			t.Fatalf("rewritten case-sensitive search matches = %+v, want only [ERROR upper]", decoded.Matches)
		}
	})

	t.Run("artifact argument validation errors skip PostToolUseFailure while admitted read errors fire it", func(t *testing.T) {
		t.Parallel()
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolUseFailure": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": `echo '{"continue":false,"stopReason":"stop-on-read-failure"}'`}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		artRef, err := hookSess.artifactStore.Put([]byte("hello world\n"))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		hookHost := hookSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-val", "cell-art-val", nil)

		hookStopped := false
		for _, req := range []codemode.BridgeArtifactRequest{
			{Op: "read", Ref: artRef, OffsetBytes: -5},
			{Op: "search", Ref: artRef, Pattern: "[unclosed"},
		} {
			req.OnHookStop = func(string) { hookStopped = true }
			_, opErr := hookHost.ArtifactOp(tripwireCtx(t), req)
			var hostErr *codemode.ArtifactHostError
			if !errors.As(opErr, &hostErr) || hostErr.Code != codeErrValidation {
				t.Fatalf("ArtifactOp(%s) err = %v, want ArtifactHostError(code=%q)", req.Op, opErr, codeErrValidation)
			}
			if hookStopped || hookSess.isToolHookStopped() {
				t.Fatalf("ArtifactOp(%s) validation error unexpectedly fired PostToolUseFailure hook", req.Op)
			}
		}

		// Admitted read failure (missing artifact) must still fire PostToolUseFailure.
		missingStopped := false
		_, missErr := hookHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:         "read",
			Ref:        "artifact:00000000000000000000000000000000",
			OnHookStop: func(string) { missingStopped = true },
		})
		var missHostErr *codemode.ArtifactHostError
		if !errors.As(missErr, &missHostErr) || missHostErr.Code != codeErrToolError {
			t.Fatalf("ArtifactOp(missing) err = %v, want ArtifactHostError(code=%q)", missErr, codeErrToolError)
		}
		if !missingStopped || !hookSess.isToolHookStopped() {
			t.Fatal("admitted read error failed to fire PostToolUseFailure hook")
		}
	})
}

func TestSearchArtifactLines_BoundsEncodedResultUnderFrameLimit(t *testing.T) {
	t.Parallel()

	sess := newSession(t)
	host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-art-search-bound", "cell-art-search-bound", nil)
	var logBuf strings.Builder
	pad := strings.Repeat("x", 4000)
	for i := range 150 {
		fmt.Fprintf(&logBuf, "ERR line=%03d %s\n", i+1, pad)
	}
	logRef, err := sess.artifactStore.Put([]byte(logBuf.String()))
	if err != nil {
		t.Fatalf("Put logBuf: %v", err)
	}
	rawRes, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
		Op:           "search",
		Ref:          logRef,
		Pattern:      `^ERR `,
		Limit:        150,
		ContextLines: 10,
	})
	if err != nil {
		t.Fatalf("ArtifactOp(search): %v", err)
	}
	raw, err := json.Marshal(rawRes)
	if err != nil {
		t.Fatalf("marshal search result: %v", err)
	}
	var decoded struct {
		Matches   []artifactSearchMatch `json:"matches"`
		Truncated bool                  `json:"truncated"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal search result: %v", err)
	}
	if !decoded.Truncated {
		t.Fatalf("expected truncated=true when overlapping context exceeds serialized budget (got %d matches)", len(decoded.Matches))
	}
	if len(decoded.Matches) == 0 {
		t.Fatal("expected at least one match to fit within serialized budget")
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

	t.Run("artifacts.search returns continuation on size cutoff and skippedOversized on oversized lines", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-art-cont", "cell-art-cont", nil)

		// 1. Serialized-size cutoff returns continuation.offsetBytes so caller can page through all matches.
		var many strings.Builder
		pad := strings.Repeat("z", 1024)
		for i := range 200 {
			fmt.Fprintf(&many, "MATCH_%03d %s\n", i, pad)
		}
		manyRef, err := sess.artifactStore.Put([]byte(many.String()))
		if err != nil {
			t.Fatalf("Put many matches: %v", err)
		}
		seen := map[string]bool{}
		var nextOff int64
		pages := 0
		for range 32 {
			raw, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
				Op:          "search",
				Ref:         manyRef,
				Pattern:     `MATCH_\d{3}`,
				OffsetBytes: nextOff,
				Limit:       200,
			})
			if err != nil {
				t.Fatalf("ArtifactOp(search page=%d off=%d): %v", pages, nextOff, err)
			}
			b, _ := json.Marshal(raw)
			var page struct {
				Matches      []artifactSearchMatch `json:"matches"`
				Truncated    bool                  `json:"truncated"`
				Continuation *struct {
					OffsetBytes int64 `json:"offsetBytes"` //nolint:tagliatelle // JS artifacts.search contract is camelCase
				} `json:"continuation"`
			}
			if err := json.Unmarshal(b, &page); err != nil {
				t.Fatalf("unmarshal search page: %v", err)
			}
			for _, m := range page.Matches {
				key := fmt.Sprintf("%d:%d", m.Line, m.ByteOffset)
				if seen[key] {
					t.Fatalf("duplicate match across continuation pages: %s", key)
				}
				seen[key] = true
			}
			pages++
			if page.Continuation == nil {
				if page.Truncated {
					t.Fatalf("page %d truncated=true without continuation", pages)
				}
				break
			}
			if !page.Truncated || page.Continuation.OffsetBytes <= nextOff {
				t.Fatalf("page %d invalid continuation: truncated=%v nextOff=%d cont=%+v", pages, page.Truncated, nextOff, page.Continuation)
			}
			nextOff = page.Continuation.OffsetBytes
		}
		if pages < 2 || len(seen) != 200 {
			t.Fatalf("paged search got %d unique matches across %d pages, want 200 across >=2 pages", len(seen), pages)
		}

		// 2. Oversized >64 KiB single line is reported in skippedOversized with truncated=true (never silently clipped with truncated=false).
		oversized := strings.Repeat("a", 80*1024) + "NEEDLE_OVERSIZED" + strings.Repeat("b", 1024) + "\nnormal_match\n"
		overRef, err := sess.artifactStore.Put([]byte(oversized))
		if err != nil {
			t.Fatalf("Put oversized: %v", err)
		}
		overRaw, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:      "search",
			Ref:     overRef,
			Pattern: `NEEDLE_OVERSIZED|normal_match`,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(search oversized): %v", err)
		}
		ob, _ := json.Marshal(overRaw)
		var overPage struct {
			Matches          []artifactSearchMatch `json:"matches"`
			Truncated        bool                  `json:"truncated"`
			SkippedOversized []struct {
				StartByte int64 `json:"startByte"` //nolint:tagliatelle // JS artifacts.search contract is camelCase
				EndByte   int64 `json:"endByte"`   //nolint:tagliatelle // JS artifacts.search contract is camelCase
			} `json:"skippedOversized"` //nolint:tagliatelle // JS artifacts.search contract is camelCase
		}
		if err := json.Unmarshal(ob, &overPage); err != nil {
			t.Fatalf("unmarshal oversized search: %v", err)
		}
		if !overPage.Truncated || len(overPage.SkippedOversized) != 1 || overPage.SkippedOversized[0].StartByte != 0 {
			t.Fatalf("oversized search = %+v, want truncated=true and 1 skippedOversized range starting at 0", overPage)
		}
		if len(overPage.Matches) != 1 || overPage.Matches[0].Line != 2 || overPage.Matches[0].Text != "normal_match" {
			t.Fatalf("oversized search matches = %+v, want line 2 normal_match", overPage.Matches)
		}
	})
}

func TestReadArtifactLineWindowAndGrep_BoundEncodedResultUnderFrameLimit(t *testing.T) {
	t.Parallel()

	t.Run("readArtifactLineWindow bounds encoded JSON under MaxFrameBytes", func(t *testing.T) {
		t.Parallel()
		var buf strings.Builder
		quotedLine := strings.Repeat(`"`, 300*1024)
		for range 12 {
			buf.WriteString(quotedLine)
			buf.WriteByte('\n')
		}
		lines, total, _, eof, err := readArtifactLineWindow(tripwireCtx(t), strings.NewReader(buf.String()), 1, 12)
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
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep StructuredValue = %T, want map[string]any", out.Result.StructuredValue)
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

	t.Run("artifacts.lines marks >512 KiB clipped line explicitly and keeps line pagination", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		longBundle := strings.Repeat("x", 600*1024)
		singleRef, err := sess.artifactStore.Put([]byte(longBundle))
		if err != nil {
			t.Fatalf("Put single-line bundle: %v", err)
		}
		twoLineRef, err := sess.artifactStore.Put([]byte(longBundle + "\nline-two\n"))
		if err != nil {
			t.Fatalf("Put two-line bundle: %v", err)
		}
		host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-lines-clip", "cell-lines-clip", nil)

		// Single-line 600 KiB bundle: eof=true for line pagination, but explicitly flagged as clipped.
		rawSingle, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:        "lines",
			Ref:       singleRef,
			StartLine: 1,
			Count:     10,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(lines single): %v", err)
		}
		mSingle := rawSingle.(map[string]any)
		if mSingle["eof"] != true {
			t.Fatalf("single-line eof = %#v, want true", mSingle["eof"])
		}
		if mSingle["truncated"] != true {
			t.Fatalf("single-line truncated = %#v, want true when line exceeded 512 KiB", mSingle["truncated"])
		}
		clipped, _ := mSingle["clippedLines"].([]int)
		if len(clipped) != 1 || clipped[0] != 1 {
			t.Fatalf("single-line clippedLines = %#v, want [1]", mSingle["clippedLines"])
		}
		hint, _ := mSingle["hint"].(string)
		if !strings.Contains(hint, "artifacts.read") {
			t.Fatalf("single-line hint = %q, want guidance referencing artifacts.read", hint)
		}

		// Two-line artifact: page 1 flags line 1 as clipped with eof=false; page 2 advances to line 2 cleanly with no clipped flag.
		rawPage1, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:        "lines",
			Ref:       twoLineRef,
			StartLine: 1,
			Count:     1,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(lines page1): %v", err)
		}
		mPage1 := rawPage1.(map[string]any)
		if mPage1["eof"] != false || mPage1["truncated"] != true {
			t.Fatalf("page1 eof=%#v truncated=%#v, want eof=false truncated=true", mPage1["eof"], mPage1["truncated"])
		}
		p1Clipped, _ := mPage1["clippedLines"].([]int)
		if len(p1Clipped) != 1 || p1Clipped[0] != 1 {
			t.Fatalf("page1 clippedLines = %#v, want [1]", mPage1["clippedLines"])
		}

		rawPage2, err := host.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:        "lines",
			Ref:       twoLineRef,
			StartLine: 2,
			Count:     1,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(lines page2): %v", err)
		}
		mPage2 := rawPage2.(map[string]any)
		p2Lines := mPage2["lines"].([]string)
		if len(p2Lines) != 1 || p2Lines[0] != "line-two" || mPage2["eof"] != true {
			t.Fatalf("page2 = %#v, want lines=[line-two] eof=true", mPage2)
		}
		if _, hasClipped := mPage2["clippedLines"]; hasClipped {
			t.Fatalf("page2 unexpectedly reported clippedLines: %#v", mPage2["clippedLines"])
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

	t.Run("bounds tag-heavy 2 MiB page under MaxFrameBytes and reconstructs full artifact", func(t *testing.T) {
		t.Parallel()
		// Angle brackets expand 6x under Go json.Marshal (\u003c / \u003e), so a 2 MiB
		// raw slice of "<tag>🚀</tag>" would exceed the 4 MiB bridge frame limit unless
		// artifacts.read fits the page to its encoded JSON budget.
		unit := "<tag>🚀</tag>"
		reps := (maxArtifactReadBytes + 128*1024) / len(unit)
		wantBig := strings.Repeat(unit, reps)
		bigRef, err := sess.artifactStore.Put([]byte(wantBig))
		if err != nil {
			t.Fatalf("Put big tag artifact: %v", err)
		}
		subHost := sess.newCodeBridgeHost(tripwireCtx(t), "outer-tag-read", "cell-tag-read", nil)
		var rebuilt strings.Builder
		var offset int64
		pages := 0
		for range 32 {
			raw, err := subHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
				Op:          "read",
				Ref:         bigRef,
				OffsetBytes: offset,
				MaxBytes:    maxArtifactReadBytes,
			})
			if err != nil {
				t.Fatalf("ArtifactOp(read offset=%d): %v", offset, err)
			}
			m := raw.(map[string]any)
			// Verify the full wire HostResponse frame fits inside MaxFrameBytes.
			frameVal, err := json.Marshal(m)
			if err != nil {
				t.Fatalf("marshal read page: %v", err)
			}
			frame, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, 1, 1, "req_tag_read", codemodewire.HostResponsePayload{
				OK:     true,
				Result: frameVal,
			})
			if err != nil {
				t.Fatalf("NewFrame(page=%d, raw=%d): %v", pages, len(frameVal), err)
			}
			var wireBuf bytes.Buffer
			if err := codemodewire.WriteFrame(&wireBuf, frame); err != nil {
				t.Fatalf("WriteFrame(page=%d) exceeded MaxFrameBytes: %v", pages, err)
			}

			chunk := m["data"].(string)
			bytesRead := m["bytesRead"].(int)
			eof := m["eof"].(bool)
			if !utf8.ValidString(chunk) || strings.ContainsRune(chunk, utf8.RuneError) {
				t.Fatalf("page %d corrupted UTF-8", pages)
			}
			if bytesRead <= 0 && !eof {
				t.Fatalf("page %d made zero progress", pages)
			}
			rebuilt.WriteString(chunk)
			offset += int64(bytesRead)
			pages++
			if eof {
				break
			}
		}
		if pages < 2 {
			t.Fatalf("expected tag-heavy 2 MiB+ artifact to split across >=2 encoded-bounded pages, got %d", pages)
		}
		if rebuilt.String() != wantBig {
			t.Fatalf("rebuilt len=%d, want exact len=%d", rebuilt.Len(), len(wantBig))
		}
	})

	t.Run("mid-rune starting offset exposes lossless base64 encoding within frame budget while valid UTF-8 stays utf8", func(t *testing.T) {
		t.Parallel()
		subHost := sess.newCodeBridgeHost(tripwireCtx(t), "outer-midrune", "cell-midrune", nil)

		// 1. Valid UTF-8 prefix returns encoding="utf8".
		rawValid, err := subHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:          "read",
			Ref:         ref,
			OffsetBytes: 0,
			MaxBytes:    6,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(valid prefix): %v", err)
		}
		mValid := rawValid.(map[string]any)
		if mValid["encoding"] != "utf8" || mValid["data"] != "alpha-" || mValid["bytesRead"] != 6 {
			t.Fatalf("valid prefix page = %#v, want encoding=utf8 data=alpha- bytesRead=6", mValid)
		}

		// 2. Starting inside multibyte rune "🚀" (byte 7 of "alpha-🚀-β-🎉-omega") returns lossless base64.
		rawMid, err := subHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
			Op:          "read",
			Ref:         ref,
			OffsetBytes: 7,
			MaxBytes:    64,
		})
		if err != nil {
			t.Fatalf("ArtifactOp(mid-rune): %v", err)
		}
		mMid := rawMid.(map[string]any)
		if mMid["encoding"] != "base64" {
			t.Fatalf("mid-rune encoding = %#v, want base64", mMid["encoding"])
		}
		decoded, decErr := base64.StdEncoding.DecodeString(mMid["data"].(string))
		if decErr != nil {
			t.Fatalf("base64 decode mid-rune page: %v", decErr)
		}
		wantTail := []byte(want)[7:]
		if !bytes.Equal(decoded, wantTail) || mMid["bytesRead"] != len(wantTail) || mMid["eof"] != true {
			t.Fatalf("mid-rune decoded=%x (len %d) bytesRead=%v eof=%v, want %x (len %d) eof=true",
				decoded, len(decoded), mMid["bytesRead"], mMid["eof"], wantTail, len(wantTail))
		}

		// 3. Large >2 MiB non-UTF8 page starting mid-rune fits base64 response inside encoded frame budget and pages losslessly to EOF.
		largeRaw := append([]byte{0x80}, bytes.Repeat([]byte("A"), maxArtifactReadBytes+64*1024)...)
		largeRef, err := sess.artifactStore.Put(largeRaw)
		if err != nil {
			t.Fatalf("Put large mid-rune artifact: %v", err)
		}
		var rebuilt []byte
		var off int64
		pages := 0
		for range 16 {
			raw, err := subHost.ArtifactOp(tripwireCtx(t), codemode.BridgeArtifactRequest{
				Op:          "read",
				Ref:         largeRef,
				OffsetBytes: off,
				MaxBytes:    maxArtifactReadBytes,
			})
			if err != nil {
				t.Fatalf("ArtifactOp(large mid-rune off=%d): %v", off, err)
			}
			m := raw.(map[string]any)
			frameVal, err := json.Marshal(m)
			if err != nil {
				t.Fatalf("marshal page: %v", err)
			}
			frame, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, 1, 1, "req_b64_read", codemodewire.HostResponsePayload{
				OK:     true,
				Result: frameVal,
			})
			if err != nil {
				t.Fatalf("NewFrame(page=%d): %v", pages, err)
			}
			var wireBuf bytes.Buffer
			if err := codemodewire.WriteFrame(&wireBuf, frame); err != nil {
				t.Fatalf("WriteFrame(page=%d) exceeded MaxFrameBytes: %v", pages, err)
			}
			var chunk []byte
			switch m["encoding"] {
			case "utf8":
				chunk = []byte(m["data"].(string))
			case "base64":
				chunk, err = base64.StdEncoding.DecodeString(m["data"].(string))
				if err != nil {
					t.Fatalf("page %d base64 decode: %v", pages, err)
				}
			default:
				t.Fatalf("page %d unexpected encoding = %#v", pages, m["encoding"])
			}
			n := m["bytesRead"].(int)
			if len(chunk) != n || (n == 0 && m["eof"] != true) {
				t.Fatalf("page %d len(chunk)=%d bytesRead=%d eof=%v", pages, len(chunk), n, m["eof"])
			}
			rebuilt = append(rebuilt, chunk...)
			off += int64(n)
			pages++
			if m["eof"] == true {
				break
			}
		}
		if pages < 2 {
			t.Fatalf("expected large base64 page to split across >=2 pages within encoded budget, got %d", pages)
		}
		if !bytes.Equal(rebuilt, largeRaw) {
			t.Fatalf("rebuilt large mid-rune bytes len=%d, want exact len=%d", len(rebuilt), len(largeRaw))
		}
	})
}

func TestRunCode_DescriptionsAdvertiseQualifiedShadowableHelpers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		desc string
	}{
		{name: "hybrid", desc: defRunCodeForMode(false).Description},
		{name: "code_mode_only", desc: defRunCodeForMode(true).Description},
	} {
		if !strings.Contains(tc.desc, "globalThis.image") || !strings.Contains(tc.desc, "globalThis.chunks") {
			t.Fatalf("%s run_code description must advertise globalThis.image and globalThis.chunks:\n%s", tc.name, tc.desc)
		}
	}
}

func TestCodeCatalog_DescribePreservesPropertiesAlongsideComposition(t *testing.T) {
	t.Parallel()
	mgrSend := hubtool.SendDefinition(tool.DefDelegateSendNamed("communicate"), true, false)
	mgrWatch := hubtool.WatchDefinition(tool.DefJobWatchNamed(nil, "communicate"))
	mgrWatchHub := mgrWatch.Parameters["properties"].(map[string]any)["hub"]
	cat := codemode.NewCatalog([]codemode.CatalogEntry{
		{
			CanonicalName:  "delegate_send",
			WireName:       "delegate_send",
			NormalizedName: "delegate_send",
			Summary:        mgrSend.Description,
			Parameters:     mgrSend.Parameters,
		},
		{
			CanonicalName:  "job_watch",
			WireName:       "job_watch",
			NormalizedName: "job_watch",
			Summary:        "Watch a Manager target",
			Parameters: map[string]any{
				"type":       "object",
				"required":   []string{"hub"},
				"properties": map[string]any{"hub": mgrWatchHub},
			},
		},
	})

	sendDTS, err := cat.Describe("delegate_send")
	if err != nil {
		t.Fatalf("Describe(delegate_send): %v", err)
	}
	for _, want := range []string{"to: string", "input_mode", "client_mutation_id", "expected_instance_id", "message"} {
		if !strings.Contains(sendDTS, want) {
			t.Fatalf("Describe(delegate_send) missing %q:\n%s", want, sendDTS)
		}
	}
	if len(sendDTS) > codemode.MaxDescribeBytes {
		t.Fatalf("Describe(delegate_send) exceeded MaxDescribeBytes: %d", len(sendDTS))
	}

	watchDTS, err := cat.Describe("job_watch")
	if err != nil {
		t.Fatalf("Describe(job_watch): %v", err)
	}
	for _, want := range []string{"hub:", "ref: string", "events", "completion"} {
		if !strings.Contains(watchDTS, want) {
			t.Fatalf("Describe(job_watch) missing %q:\n%s", want, watchDTS)
		}
	}
}

type artifactTestReaderFunc func([]byte) (int, error)

func (f artifactTestReaderFunc) Read(p []byte) (int, error) { return f(p) }

type artifactTestSearchSourceFunc func(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error)

func (f artifactTestSearchSourceFunc) ReadWindow(offset int64, maxBytes int) (jobstore.OutputWindowSnapshot, error) {
	return f(offset, maxBytes)
}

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

func TestRunCode_LLMQueryRunsFreshAutoFastAndOneShotRepair(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	baseProfile := NewOpenAIProfile("gpt-5.2")
	_, wantFastModel := baseProfile.CheapModelRef()

	var (
		mu   sync.Mutex
		reqs []llm.Request
	)
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			mu.Lock()
			reqs = append(reqs, req)
			n := len(reqs)
			mu.Unlock()
			last := req.Messages[len(req.Messages)-1].Text()
			switch {
			case strings.Contains(last, "REPEAT_PROMPT"):
				mood := "pos"
				if n == 2 {
					mood = "neg"
				}
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(fmt.Sprintf(`{"mood":%q}`, mood)),
					Usage:    llm.Usage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50},
				}, nil
			case strings.Contains(last, "REPAIR_PROMPT"):
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"score":99}`),
					Usage:    llm.Usage{InputTokens: 20, OutputTokens: 5, TotalTokens: 25},
				}, nil
			default:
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
		StateDir:       dir,
		CodeMode:       true,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		testOnly:       testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	host := &sessionCodeBridgeHost{session: sess, outerTurnCtx: tripwireCtx(t), outerCallID: "outer-llm", cellID: "cell-llm"}

	simpleEnum := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mood": map[string]any{"type": "string", "enum": []any{"pos", "neg"}},
		},
		"required": []any{"mood"},
	}

	// 1. Omitted model on a simple schema uses the session model, and repeated
	// identical prompts each run a fresh sample instead of a cached reply.
	r1 := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{
		QueryID: "q-repeat-1",
		Prompt:  "REPEAT_PROMPT",
		Schema:  simpleEnum,
	})
	r2 := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{
		QueryID: "q-repeat-2",
		Prompt:  "REPEAT_PROMPT",
		Schema:  simpleEnum,
	})
	if r1.Err != nil || r2.Err != nil {
		t.Fatalf("repeated llm.query errors: r1=%v r2=%v", r1.Err, r2.Err)
	}
	if m1, _ := r1.Data.(map[string]any); m1["mood"] != "pos" {
		t.Fatalf("r1.Data = %#v, want {mood:pos}", r1.Data)
	}
	if m2, _ := r2.Data.(map[string]any); m2["mood"] != "neg" {
		t.Fatalf("r2.Data = %#v, want the fresh second sample {mood:neg}", r2.Data)
	}
	mu.Lock()
	afterRepeat := len(reqs)
	repeatModels := []string{reqs[0].Model, reqs[1].Model}
	mu.Unlock()
	if afterRepeat != 2 {
		t.Fatalf("outbound requests for repeated prompts = %d, want 2 fresh samples", afterRepeat)
	}
	if repeatModels[0] != "gpt-5.2" || repeatModels[1] != "gpt-5.2" {
		t.Fatalf("omitted-model simple-schema routes = %v, want session model gpt-5.2", repeatModels)
	}

	// 2. Explicit model:"fast" opts into the cheap tier.
	rFast := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{
		QueryID: "q-fast",
		Prompt:  "REPEAT_PROMPT",
		Model:   "fast",
		Schema:  simpleEnum,
	})
	if rFast.Err != nil {
		t.Fatalf("explicit fast llm.query error: %v", rFast.Err)
	}
	mu.Lock()
	fastModel := reqs[2].Model
	mu.Unlock()
	if fastModel != wantFastModel {
		t.Fatalf("explicit fast model = %q, want cheap model %q", fastModel, wantFastModel)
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
	rRepair := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{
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
	finalCalls := len(reqs)
	mu.Unlock()
	if finalCalls != 5 {
		t.Fatalf("total outbound calls = %d, want 5 (2 repeats + 1 fast + 2 repair)", finalCalls)
	}
}

func TestRunCode_LLMQueryOutputTruncationBillsUsageAndRetriesFresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var mu sync.Mutex
	var reqs []llm.Request
	adapter := &codeModeCallbackAdapter{
		provider: "openai",
		handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
			mu.Lock()
			reqs = append(reqs, req)
			n := len(reqs)
			mu.Unlock()
			if n == 1 {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant("partial answer"),
					Finish:   llm.FinishReason{Reason: llm.FinishReasonLength},
					Usage:    llm.Usage{InputTokens: 30, OutputTokens: 4, TotalTokens: 34},
				}, nil
			}
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("complete answer"),
				Usage:    llm.Usage{InputTokens: 30, OutputTokens: 5, TotalTokens: 35},
			}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		CodeMode:       true,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		testOnly:       testConfig{skipGitSnapshot: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	host := &sessionCodeBridgeHost{session: sess, outerTurnCtx: tripwireCtx(t), outerCallID: "outer-trunc", cellID: "cell-trunc"}

	first := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{QueryID: "q-trunc-1", Prompt: "TRUNCATION_PROMPT"})
	if !errors.Is(first.Err, singlecall.ErrOutputTruncated) {
		t.Fatalf("first Err = %v, want singlecall.ErrOutputTruncated", first.Err)
	}
	if first.Text != "partial answer" {
		t.Fatalf("first Text = %q, want the partial reply", first.Text)
	}
	if first.Usage.TotalTokens != 34 || first.Usage.InputTokens != 30 || first.Usage.OutputTokens != 4 {
		t.Fatalf("first Usage = %+v, want billed 30/4/34", first.Usage)
	}
	if first.ActualRoute == "" || first.AttemptGroupID == "" {
		t.Fatalf("first provenance = route %q group %q, want both populated", first.ActualRoute, first.AttemptGroupID)
	}
	if got := sess.contextMgr.CumulativeUsage(); got.TotalTokens != 34 {
		t.Fatalf("contextMgr usage after truncated reply = %+v, want 34 total tokens billed", got)
	}

	second := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{QueryID: "q-trunc-2", Prompt: "TRUNCATION_PROMPT"})
	if second.Err != nil {
		t.Fatalf("retry Err = %v, want a fresh complete completion", second.Err)
	}
	if second.Text != "complete answer" {
		t.Fatalf("retry Text = %q, want a fresh complete answer", second.Text)
	}
	mu.Lock()
	outbound := len(reqs)
	mu.Unlock()
	if outbound != 2 {
		t.Fatalf("outbound requests = %d, want 2 (the retry must run a fresh request)", outbound)
	}
}

func TestCodeMode_ResolveCodeWorkerPoolReusesEnforcedSandboxFacts(t *testing.T) {
	// Not parallel: swaps package-level probeCodeWorkerHost.
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	bwrapFacts := sandbox.HostFacts{
		OS:           "linux",
		Home:         t.TempDir(),
		BwrapPath:    "/usr/bin/bwrap",
		BwrapCapable: true,
	}
	seatbeltFacts := sandbox.HostFacts{
		OS:              "darwin",
		Home:            t.TempDir(),
		SandboxExecPath: "/usr/bin/sandbox-exec",
	}

	makeEnforcedEnv := func(t *testing.T, facts sandbox.HostFacts) *execenv.LocalExecutionEnvironment {
		t.Helper()
		workDir := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(workDir)
		t.Cleanup(env.Cleanup)
		net := true
		rp, err := sandbox.ResolveNamed(sandbox.ModeReadOnly.String(), &net, facts, workDir, nil)
		if err != nil {
			t.Fatalf("ResolveNamed: %v", err)
		}
		if err := env.EnableSandbox(rp); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
		return env
	}

	assertWrappedBackend := func(t *testing.T, cfg SessionConfig, env *execenv.LocalExecutionEnvironment, wantBin string) {
		t.Helper()
		facts, _ := resolveCodeWorkerHostFacts(cfg, env, nil)
		wrapper, err := sandbox.NewCodeWorkerWrapper(facts, exePath)
		if err != nil || wrapper == nil {
			t.Fatalf("NewCodeWorkerWrapper(%+v) = (wrapper=%v err=%v), want non-nil wrapper", facts, wrapper, err)
		}
		name, args, err := wrapper.Wrap(cfg.CodeWorkerCommand)
		if err != nil || name != wantBin || len(args) == 0 {
			t.Fatalf("wrapper.Wrap(%v) = (name=%q args=%v err=%v), want (%q, non-empty args, nil)", cfg.CodeWorkerCommand, name, args, err, wantBin)
		}
	}

	t.Run("enforced_linux_bwrap_skips_reprobe", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return bwrapFacts
		})
		cfg := SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
		}
		env := makeEnforcedEnv(t, bwrapFacts)
		pool, owns, _ := resolveCodeWorkerPoolWithFacts(cfg, env, nil)
		if pool == nil || !owns || !pool.HasSpawnFn() {
			t.Fatalf("resolveCodeWorkerPoolWithFacts = (pool=%v owns=%v hasSpawn=%v), want owned pool with SpawnFn", pool, owns, pool != nil && pool.HasSpawnFn())
		}
		assertWrappedBackend(t, cfg, env, bwrapFacts.BwrapPath)
		if probes != 0 {
			t.Fatalf("probeCodeWorkerHost called %d times for enforced bwrap env, want 0", probes)
		}
	})

	t.Run("enforced_darwin_seatbelt_skips_reprobe", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return seatbeltFacts
		})
		cfg := SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
		}
		env := makeEnforcedEnv(t, seatbeltFacts)
		pool, owns, _ := resolveCodeWorkerPoolWithFacts(cfg, env, nil)
		if pool == nil || !owns || !pool.HasSpawnFn() {
			t.Fatalf("resolveCodeWorkerPoolWithFacts = (pool=%v owns=%v hasSpawn=%v), want owned pool with SpawnFn", pool, owns, pool != nil && pool.HasSpawnFn())
		}
		assertWrappedBackend(t, cfg, env, seatbeltFacts.SandboxExecPath)
		if probes != 0 {
			t.Fatalf("probeCodeWorkerHost called %d times for enforced seatbelt env, want 0", probes)
		}
	})

	t.Run("test_prober_takes_precedence", func(t *testing.T) {
		var defaultProbes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			defaultProbes++
			return bwrapFacts
		})
		var customProbes int
		custom := &countingSandboxProber{
			inner: sandboxtest.FakeProber{Facts: bwrapFacts},
			calls: &customProbes,
		}
		cfg := SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			testOnly:          testConfig{sandboxProber: custom},
		}
		pool, owns, _ := resolveCodeWorkerPoolWithFacts(cfg, makeEnforcedEnv(t, bwrapFacts), nil)
		if pool == nil || !owns || !pool.HasSpawnFn() {
			t.Fatalf("resolveCodeWorkerPoolWithFacts = (pool=%v owns=%v), want owned pool with SpawnFn", pool, owns)
		}
		if customProbes != 1 || defaultProbes != 0 {
			t.Fatalf("probes = (custom=%d default=%d), want (1, 0)", customProbes, defaultProbes)
		}
	})

	t.Run("unsandboxed_env_probes_once", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return sandbox.HostFacts{OS: "linux"}
		})
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		pool, owns, _ := resolveCodeWorkerPoolWithFacts(SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
		}, env, nil)
		if pool == nil || !owns || !pool.HasSpawnFn() {
			t.Fatalf("resolveCodeWorkerPoolWithFacts = (pool=%v owns=%v), want owned pool with SpawnFn", pool, owns)
		}
		if probes != 1 {
			t.Fatalf("probeCodeWorkerHost called %d times for unsandboxed env, want 1", probes)
		}
	})

	t.Run("disabled_or_no_command_does_not_probe", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return bwrapFacts
		})
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		resolveCodeWorkerPoolWithFacts(SessionConfig{CodeMode: false, CodeWorkerCommand: []string{exePath, "_code-worker"}}, env, nil)
		resolveCodeWorkerPoolWithFacts(SessionConfig{CodeMode: true}, env, nil)
		if probes != 0 {
			t.Fatalf("probeCodeWorkerHost called %d times when disabled or missing command, want 0", probes)
		}
	})

	t.Run("enforced_policy_without_binary_falls_back_to_probe", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return sandbox.HostFacts{OS: "linux"}
		})
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		env.Sandbox = &sandbox.ResolvedPolicy{
			Mode:    sandbox.ModeReadOnly,
			Backend: sandbox.BackendBwrap,
		}
		pool, owns, _ := resolveCodeWorkerPoolWithFacts(SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
		}, env, nil)
		if pool == nil || !owns || !pool.HasSpawnFn() {
			t.Fatalf("resolveCodeWorkerPoolWithFacts = (pool=%v owns=%v), want owned pool with SpawnFn", pool, owns)
		}
		if probes != 1 {
			t.Fatalf("probeCodeWorkerHost called %d times for binary-less policy, want 1", probes)
		}
	})

	t.Run("unconfirmed_bwrap_policy_falls_back_to_probe", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return sandbox.HostFacts{OS: "linux"}
		})
		unconfirmedFacts := sandbox.HostFacts{
			OS:           "linux",
			Home:         t.TempDir(),
			BwrapPath:    "/usr/bin/bwrap",
			BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckFailed }),
		}
		pool, owns, _ := resolveCodeWorkerPoolWithFacts(SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
		}, makeEnforcedEnv(t, unconfirmedFacts), nil)
		if pool == nil || !owns || !pool.HasSpawnFn() {
			t.Fatalf("resolveCodeWorkerPoolWithFacts = (pool=%v owns=%v), want owned pool with SpawnFn", pool, owns)
		}
		if probes != 1 {
			t.Fatalf("probeCodeWorkerHost called %d times for unconfirmed bwrap policy, want 1", probes)
		}
	})
}

type countingSandboxProber struct {
	inner sandbox.Prober
	calls *int
}

func (c *countingSandboxProber) Probe() sandbox.HostFacts {
	*c.calls++
	return c.inner.Probe()
}

func TestCodeModeSandboxProbeReuse(t *testing.T) {
	// Not parallel: swaps package-level probeCodeWorkerHost.
	exePath := filepath.Join(t.TempDir(), "evener")
	if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	newFacts := func(home string) sandbox.HostFacts {
		return sandbox.HostFacts{
			OS:                 "linux",
			Home:               home,
			BwrapPath:          "/usr/bin/bwrap",
			BwrapCapable:       true,
			DeveloperToolRoots: []string{"/opt/dev-tools"},
		}
	}
	newClient := func() *llm.Client {
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		return c
	}

	t.Run("fresh_session_reuses_test_prober_across_codemode_and_delegate", func(t *testing.T) {
		home := t.TempDir()
		stateDir := t.TempDir()
		runDir := t.TempDir()
		var probes int
		prober := &countingSandboxProber{
			inner: sandboxtest.FakeProber{Facts: newFacts(home)},
			calls: &probes,
		}
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		sess, err := NewSession(newClient(), NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
			StateDir:          stateDir,
			RendezvousDir:     runDir,
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			MaxSubagentDepth:  1,
			testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: prober},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		if !sess.canRunCode() {
			t.Fatal("expected run_code to be enabled")
		}
		if sess.reg.Get("delegate") == nil {
			t.Fatal("expected delegate tool to be registered")
		}
		if probes != 1 {
			t.Fatalf("sandboxProber called %d times, want 1", probes)
		}
		got := sess.sandboxHostFactsForEnv(env)
		if got.Home != home || len(got.DeveloperToolRoots) != 1 || got.DeveloperToolRoots[0] != "/opt/dev-tools" {
			t.Fatalf("sandboxHostFactsForEnv lost full facts: %+v", got)
		}
		wantStateDir := schematest.ResolvedPath(t, stateDir)
		if got.SessionStateDir != wantStateDir || got.EvenerRunDir != runDir {
			t.Fatalf("session dirs = (state=%q run=%q), want (%q, %q)", got.SessionStateDir, got.EvenerRunDir, wantStateDir, runDir)
		}
		inherited, ok := probedSandboxHostFacts(sess.cfg.LifetimeContext)
		if !ok || inherited.Home != home || inherited.SessionStateDir != "" || inherited.EvenerRunDir != "" {
			t.Fatalf("root LifetimeContext facts = (%+v, ok=%t), want raw facts for home=%q without session dirs", inherited, ok, home)
		}
	})

	t.Run("fresh_session_reuses_preprobed_facts_and_skips_probe", func(t *testing.T) {
		home := t.TempDir()
		stateDir := t.TempDir()
		runDir := t.TempDir()
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return newFacts(t.TempDir())
		})
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		ctx := WithProbedSandboxHostFacts(context.Background(), newFacts(home))
		sess, err := NewSession(newClient(), NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
			LifetimeContext:   ctx,
			StateDir:          stateDir,
			RendezvousDir:     runDir,
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			MaxSubagentDepth:  1,
			testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		if probes != 0 {
			t.Fatalf("probeCodeWorkerHost called %d times with pre-probed facts, want 0", probes)
		}
		got := sess.sandboxHostFactsForEnv(env)
		wantStateDir := schematest.ResolvedPath(t, stateDir)
		if got.Home != home || got.SessionStateDir != wantStateDir || got.EvenerRunDir != runDir {
			t.Fatalf("sandboxHostFactsForEnv = %+v, want home=%q state=%q run=%q", got, home, wantStateDir, runDir)
		}
	})

	t.Run("fresh_session_test_prober_precedes_preprobed_facts", func(t *testing.T) {
		testHome := t.TempDir()
		ctxHome := t.TempDir()
		var probes int
		prober := &countingSandboxProber{
			inner: sandboxtest.FakeProber{Facts: newFacts(testHome)},
			calls: &probes,
		}
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		ctx := WithProbedSandboxHostFacts(context.Background(), newFacts(ctxHome))
		sess, err := NewSession(newClient(), NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
			LifetimeContext:   ctx,
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			MaxSubagentDepth:  1,
			testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: prober},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		if probes != 1 {
			t.Fatalf("sandboxProber called %d times, want 1", probes)
		}
		if got := sess.sandboxHostFactsForEnv(env); got.Home != testHome {
			t.Fatalf("Home = %q, want test prober home %q", got.Home, testHome)
		}
	})

	t.Run("enforced_policy_minimal_facts_are_not_returned_as_full", func(t *testing.T) {
		var probes int
		testswap.Swap(t, &probeCodeWorkerHost, func() sandbox.HostFacts {
			probes++
			return newFacts(t.TempDir())
		})
		workDir := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(workDir)
		t.Cleanup(env.Cleanup)
		net := true
		rp, err := sandbox.ResolveNamed(sandbox.ModeReadOnly.String(), &net, newFacts(t.TempDir()), workDir, nil)
		if err != nil {
			t.Fatalf("ResolveNamed: %v", err)
		}
		if err := env.EnableSandbox(rp); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
		pool, owns, fullFacts := resolveCodeWorkerPoolWithFacts(SessionConfig{
			CodeMode:          true,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
		}, env, nil)
		t.Cleanup(func() {
			if owns && pool != nil {
				pool.Close()
			}
		})
		if probes != 0 {
			t.Fatalf("probeCodeWorkerHost called %d times, want 0", probes)
		}
		if fullFacts != nil {
			t.Fatalf("expected nil fullFacts for minimal policy projection, got %+v", *fullFacts)
		}
		if pool == nil || !pool.HasSpawnFn() {
			t.Fatal("expected code worker pool with SpawnFn from policy projection")
		}
	})

	t.Run("resumed_session_with_sandbox_and_codemode_probes_once", func(t *testing.T) {
		home := t.TempDir()
		stateDir := t.TempDir()
		runDir := t.TempDir()
		var probes int
		prober := &countingSandboxProber{
			inner: sandboxtest.FakeProber{Facts: newFacts(home)},
			calls: &probes,
		}
		codeMode := true
		meta := schema.SessionMeta{
			ID:        identifier.MustNewSessionID(),
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    (SessionConfig{Sandbox: "restricted", CodeMode: true, MaxSubagentDepth: 1}).toSnapshot(),
		}
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		sess, err := RestoreSessionFromMetaWithConfig(newClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
			StateDir:          stateDir,
			RendezvousDir:     runDir,
			CodeMode:          &codeMode,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: prober},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(sess.Close)
		if env.Sandbox == nil || !env.Sandbox.Enforced() {
			t.Fatal("expected resumed sandbox to be enforced")
		}
		if !sess.canRunCode() {
			t.Fatal("expected run_code to be enabled on resume")
		}
		if sess.reg.Get("delegate") == nil {
			t.Fatal("expected delegate tool to be registered on resume")
		}
		if probes != 1 {
			t.Fatalf("sandboxProber called %d times on sandboxed resume, want 1", probes)
		}
		got := sess.sandboxHostFactsForEnv(env)
		if got.Home != home || len(got.DeveloperToolRoots) != 1 || got.DeveloperToolRoots[0] != "/opt/dev-tools" {
			t.Fatalf("sandboxHostFactsForEnv lost full facts on resume: %+v", got)
		}
		wantStateDir := schematest.ResolvedPath(t, stateDir)
		if got.SessionStateDir != wantStateDir || got.EvenerRunDir != runDir {
			t.Fatalf("session dirs = (state=%q run=%q), want (%q, %q)", got.SessionStateDir, got.EvenerRunDir, wantStateDir, runDir)
		}
		inherited, ok := probedSandboxHostFacts(sess.cfg.LifetimeContext)
		if !ok || inherited.Home != home || inherited.SessionStateDir != "" || inherited.EvenerRunDir != "" {
			t.Fatalf("restored root LifetimeContext facts = (%+v, ok=%t), want raw facts for home=%q without session dirs", inherited, ok, home)
		}
	})

	t.Run("resumed_session_without_sandbox_and_with_codemode_probes_once", func(t *testing.T) {
		home := t.TempDir()
		var probes int
		prober := &countingSandboxProber{
			inner: sandboxtest.FakeProber{Facts: newFacts(home)},
			calls: &probes,
		}
		codeMode := true
		meta := schema.SessionMeta{
			ID:        identifier.MustNewSessionID(),
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    (SessionConfig{CodeMode: true, MaxSubagentDepth: 1}).toSnapshot(),
		}
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		sess, err := RestoreSessionFromMetaWithConfig(newClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
			CodeMode:          &codeMode,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: prober},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(sess.Close)
		if !sess.canRunCode() {
			t.Fatal("expected run_code to be enabled on resume")
		}
		if probes != 1 {
			t.Fatalf("sandboxProber called %d times on unsandboxed resume, want 1", probes)
		}
		if got := sess.sandboxHostFactsForEnv(env); got.Home != home {
			t.Fatalf("Home = %q, want %q", got.Home, home)
		}
	})

	t.Run("resumed_session_damaged_transcript_skips_sandbox_probe", func(t *testing.T) {
		stateDir := t.TempDir()
		sessionID := identifier.MustNewSessionID()
		tpath := schema.SessionTranscriptPath(stateDir, sessionID)
		if err := os.MkdirAll(filepath.Dir(tpath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tpath, []byte("{not valid json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var probes int
		prober := &countingSandboxProber{
			inner: sandboxtest.FakeProber{Facts: newFacts(t.TempDir())},
			calls: &probes,
		}
		codeMode := true
		meta := schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    (SessionConfig{Sandbox: "restricted", CodeMode: true, MaxSubagentDepth: 1}).toSnapshot(),
		}
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		_, err := RestoreSessionFromMetaWithConfig(newClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
			StateDir:          stateDir,
			CodeMode:          &codeMode,
			CodeWorkerCommand: []string{exePath, "_code-worker"},
			testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: prober},
		})
		if err == nil {
			t.Fatal("expected damaged transcript restore to fail")
		}
		if probes != 0 {
			t.Fatalf("sandboxProber called %d times for damaged transcript, want 0", probes)
		}
		if env.Sandbox != nil {
			t.Fatalf("env.Sandbox should remain nil on damaged transcript, got %+v", env.Sandbox)
		}
	})
}
