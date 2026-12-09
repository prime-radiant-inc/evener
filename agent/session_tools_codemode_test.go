package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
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
		linePool := codemode.NewWorkerPool(codemode.PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "line-limit-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker("line-limit-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    thirtyLines,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
				}), nil
			},
		})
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
		tailPool := codemode.NewWorkerPool(codemode.PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "tail-strategy-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker("tail-strategy-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    tailText,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
				}), nil
			},
		})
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
