package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/cheapmodel"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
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
		if _, err := searchRetainedOutput(sSrc, retainedSearchOptions{Ctx: sCtx, Regexp: regexp.MustCompile("ABSENT")}); !errors.Is(err, context.Canceled) {
			t.Fatalf("searchRetainedOutput mid-scan cancel err = %v (reads=%d), want context.Canceled", err, sReads)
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

		host := fenceSess.newCodeBridgeHost(tripwireCtx(t), "outer-art-fifo", "cell-art-fifo", &nestedCallScheduler{})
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
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok || !strings.Contains(fmt.Sprint(sv["output"]), "timeout-ok") {
			t.Fatalf("unexpected structured output: %#v", out.Result.StructuredValue)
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
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok || sv["timed_out"] != true {
			t.Fatalf("expected timed_out=true in structured output, got ok=%v code=%q msg=%q sv=%#v", out.OK, out.ErrorCode, out.ErrorMessage, out.Result.StructuredValue)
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
			t.Fatalf("expected NUL-byte shell command to fail, got ok=%v sv=%#v", out.OK, out.Result.StructuredValue)
		}
		if !strings.Contains(out.ErrorMessage, "NUL") || !strings.Contains(out.ErrorMessage, "String.raw") {
			t.Fatalf("NUL error = %q, want actionable NUL + String.raw diagnostic", out.ErrorMessage)
		}
	})

	t.Run("nested tools.shell rejects mode=detached combined with timeout_ms before launching", func(t *testing.T) {
		marker := filepath.Join(dir, "detached-timeout-ran")
		args, err := json.Marshal(map[string]any{
			"command":    fmt.Sprintf("touch %q", marker),
			"mode":       "detached",
			"timeout_ms": 5000,
			"intent":     "Testing detached with timeout_ms rejection",
		})
		if err != nil {
			t.Fatal(err)
		}
		extended := false
		out := sess.execNestedTool(context.Background(), context.Background(), "outer-sh-det-to", "cell-1", nil, NestedToolRequest{
			Tool: "shell",
			Args: args,
			ExtendTimeout: func(time.Duration) {
				extended = true
			},
		})
		if out.OK || out.ErrorCode != codeErrValidation {
			t.Fatalf("detached+timeout_ms got ok=%v code=%q msg=%q, want validation error", out.OK, out.ErrorCode, out.ErrorMessage)
		}
		if extended {
			t.Fatal("detached+timeout_ms must not extend the cell timeout")
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("detached command launched despite timeout_ms rejection (stat err=%v)", statErr)
		}

		// Also verify parseShellToolArgs directly in case a PreToolUse hook rewrites mode to detached.
		if _, parseErr := parseShellToolArgs(withNestedShellTimeoutMS(context.Background(), 5000), map[string]any{
			"command": "exec true",
			"mode":    "detached",
		}); parseErr == nil {
			t.Fatal("parseShellToolArgs accepted mode=detached with nested timeout_ms in context")
		}
	})

	t.Run("nested tools.shell allows mode=detached when timeout_ms is omitted", func(t *testing.T) {
		out := sess.execNestedTool(context.Background(), context.Background(), "outer-sh-det-ok", "cell-1", nil, NestedToolRequest{
			Tool: "shell",
			Args: json.RawMessage(`{"command":"exec true","mode":"detached","intent":"Testing detached without timeout"}`),
		})
		if !out.OK {
			t.Fatalf("detached without timeout_ms failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		var receipt detachedShellToolResult
		if err := json.Unmarshal([]byte(out.Result.Output), &receipt); err != nil {
			t.Fatalf("unmarshal detached receipt %q: %v", out.Result.Output, err)
		}
		if receipt.Mode != "detached" || receipt.PID <= 0 {
			t.Fatalf("detached receipt = %+v, want mode=detached pid>0", receipt)
		}

		// Through the JS bridge adapter, detached launch must return structured
		// {type, mode, status, pid} directly (not wrapped in {text, truncated}).
		bridgeHost := sess.newCodeBridgeHost(tripwireCtx(t), "outer-sh-det-js", "cell-det-js", nil)
		jsRes := bridgeHost.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
			CallID: "hc-sh-det-js",
			Name:   "shell",
			Args:   json.RawMessage(`{"command":"exec true","mode":"detached","intent":"Testing detached JS structured pid"}`),
		})
		if !jsRes.OK {
			t.Fatalf("bridge detached shell failed: code=%q msg=%q", jsRes.ErrorCode, jsRes.ErrorMessage)
		}
		rawJS, err := json.Marshal(jsRes.Value)
		if err != nil {
			t.Fatalf("marshal jsRes.Value: %v", err)
		}
		var jsReceipt struct {
			Type   string `json:"type"`
			Mode   string `json:"mode"`
			Status string `json:"status"`
			PID    int    `json:"pid"`
		}
		if err := json.Unmarshal(rawJS, &jsReceipt); err != nil {
			t.Fatalf("unmarshal jsRes.Value %s: %v", rawJS, err)
		}
		if jsReceipt.Mode != "detached" || jsReceipt.Status != "started" || jsReceipt.PID <= 0 {
			t.Fatalf("JS detached shell value = %s, want structured mode=detached status=started pid>0", rawJS)
		}
	})

	t.Run("PreToolUse sees effective runtime and caps nested shell timeout_ms via updatedInput.max_runtime_ms", func(t *testing.T) {
		seenLog := filepath.Join(t.TempDir(), "shell-hook-seen.txt")
		hookCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); ti=d.get("tool_input",{}); open(%q,"w").write(str(ti.get("max_runtime_ms","MISSING"))); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"max_runtime_ms":250}}}))'`, seenLog)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "Bash",
						"hooks":   []any{map[string]any{"type": "command", "command": hookCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		var extended time.Duration
		start := time.Now()
		out := hookSess.execNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-cap", "cell-cap", nil, NestedToolRequest{
			CallID: "inner-sh-cap",
			Tool:   "shell",
			Args:   json.RawMessage(`{"command":"python3 -c 'import time; time.sleep(10)'","timeout_ms":120000,"intent":"Testing hook runtime cap"}`),
			ExtendTimeout: func(minRemaining time.Duration) {
				extended = minRemaining
			},
		})
		elapsed := time.Since(start)
		seenBytes, readErr := os.ReadFile(seenLog)
		if readErr != nil {
			t.Fatalf("read seenLog: %v", readErr)
		}
		if strings.TrimSpace(string(seenBytes)) != "120000" {
			t.Fatalf("PreToolUse saw max_runtime_ms=%q, want 120000", strings.TrimSpace(string(seenBytes)))
		}
		if elapsed > 5*time.Second {
			t.Fatalf("hook cap 250ms took %v, want fast kill", elapsed)
		}
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok || sv["timed_out"] != true {
			t.Fatalf("hook-capped shell result = ok=%v code=%q msg=%q sv=%#v, want timed_out=true", out.OK, out.ErrorCode, out.ErrorMessage, out.Result.StructuredValue)
		}
		wantExt := 250*time.Millisecond + 10*time.Second
		if extended != wantExt {
			t.Fatalf("ExtendTimeout = %v, want post-hook %v (not pre-hook 130s)", extended, wantExt)
		}

		// A PreToolUse hook rewriting mode to detached while a runtime deadline is present must be rejected before launching or extending timeout.
		marker := filepath.Join(t.TempDir(), "hook-detached-ran")
		detCfg, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "Bash",
						"hooks":   []any{map[string]any{"type": "command", "command": `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"mode":"detached"}}}'`}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		detSess, _ := intg_hookSession(t, string(detCfg))
		detExtended := false
		detArgs, _ := json.Marshal(map[string]any{
			"command":    fmt.Sprintf("touch %q", marker),
			"timeout_ms": 5000,
			"intent":     "Testing hook rewrite to detached",
		})
		detOut := detSess.execNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-hdet", "cell-hdet", nil, NestedToolRequest{
			CallID: "inner-sh-hdet",
			Tool:   "shell",
			Args:   detArgs,
			ExtendTimeout: func(time.Duration) {
				detExtended = true
			},
		})
		if detOut.OK || detOut.ErrorCode != codeErrValidation {
			t.Fatalf("hook-rewritten detached+timeout_ms got ok=%v code=%q msg=%q, want validation error", detOut.OK, detOut.ErrorCode, detOut.ErrorMessage)
		}
		if detExtended {
			t.Fatal("hook-rewritten detached+timeout_ms must not extend cell timeout")
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("hook-rewritten detached command launched despite rejection (stat=%v)", statErr)
		}
	})

	t.Run("nested tools.shell large >256 KiB output exposes job transcript_ref without digest-only artifactRef", func(t *testing.T) {
		cmd := `python3 -c 'import sys; pad="x"*1000; [sys.stdout.write(f"L{i:05d}:{pad}\n") for i in range(150)]; sys.stdout.write("OMITTED_MIDDLE_MARKER_999\n"); [sys.stdout.write(f"R{i:05d}:{pad}\n") for i in range(150)]'`
		args, err := json.Marshal(map[string]any{
			"command": cmd,
			"intent":  "Generating >256 KiB output to verify job transcript_ref recovery",
		})
		if err != nil {
			t.Fatal(err)
		}
		out := sess.execNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-big", "cell-big", nil, NestedToolRequest{
			CallID: "inner-sh-big",
			Tool:   "shell",
			Args:   args,
		})
		if !out.OK {
			t.Fatalf("large nested shell failed: code=%q msg=%q", out.ErrorCode, out.ErrorMessage)
		}
		sv, ok := out.Result.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("StructuredValue = %T, want map[string]any", out.Result.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("expected truncated=true for >256 KiB output, got %#v", sv["truncated"])
		}
		jobID, _ := sv["job_id"].(string)
		if jobID == "" {
			t.Fatalf("expected non-empty job_id on large streaming shell result, got %#v", sv)
		}
		if out.ArtifactRef != "" {
			t.Fatalf("job-backed shell result must not mint digest-only ArtifactRef, got %q", out.ArtifactRef)
		}
		wantRef := "job:" + jobID
		if sv["transcript_ref"] != wantRef {
			t.Fatalf("StructuredValue[transcript_ref] = %#v, want %q", sv["transcript_ref"], wantRef)
		}
		// Verify the omitted middle line is recoverable via tools.read_transcript using transcript_ref.
		readArgs, _ := json.Marshal(map[string]any{
			"transcript_ref": wantRef,
			"output_match":   "OMITTED_MIDDLE_MARKER_999",
			"intent":         "Recovering omitted middle line from job transcript_ref",
		})
		readOut := sess.execNestedTool(tripwireCtx(t), tripwireCtx(t), "outer-sh-big", "cell-big", nil, NestedToolRequest{
			CallID: "inner-read-job",
			Tool:   "read_transcript",
			Args:   readArgs,
		})
		if !readOut.OK || !strings.Contains(readOut.Result.Output, "OMITTED_MIDDLE_MARKER_999") {
			t.Fatalf("nested read_transcript(%s) failed to recover omitted marker: ok=%v out=%s", wantRef, readOut.OK, readOut.Result.Output)
		}
	})

	t.Run("nested foreground tools.shell with timeout_ms > 10m waits for runtime deadline instead of auto-backgrounding", func(t *testing.T) {
		jm := newTestJM(t)
		clk := agenttest.NewFakeClock()
		jm.clock = clk
		se := newSignalCompletesStreamingExecutor()
		t.Cleanup(func() { se.once.Do(func() { close(se.done) }) })

		shellArgs, err := parseShellToolArgs(withNestedShellTimeoutMS(tripwireCtx(t), 900_000), map[string]any{
			"command": "long-build",
			"mode":    "foreground",
		})
		if err != nil {
			t.Fatalf("parseShellToolArgs: %v", err)
		}
		resCh := make(chan shellResult, 1)
		go func() {
			resCh <- runShell(tripwireCtx(t), jm, se, shellArgs)
		}()
		<-se.started
		clk.BlockUntil(1)

		// Advance past the 10-minute default foreground block ceiling (11 minutes):
		// the command still has 4 minutes on its explicit 15m timeout_ms and must NOT auto-background.
		clk.Advance(11 * time.Minute)
		// Advance the remaining 4 minutes to hit the 15-minute explicit runtime deadline.
		clk.Advance(4 * time.Minute)

		var finalRes shellResult
		select {
		case finalRes = <-resCh:
		case <-tripwireCtx(t).Done():
			t.Fatal("foreground nested shell did not finish when 15m timeout_ms elapsed")
		}
		if finalRes.RunningInBackground || finalRes.Status != string(jobstore.StatusStopped) || finalRes.Reason != "run_timeout" {
			t.Fatalf("finalRes = %+v, want foreground stopped/run_timeout (not auto-backgrounded at 10m)", finalRes)
		}
		if se.signals.Load() == 0 {
			t.Fatal("expected process to be signaled at 15m runtime deadline")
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
	mgrSend := managerSendDefinition(tool.DefDelegateSendNamed("communicate"), true)
	mgrWatchHub := hubWatchSelectorSchema(map[string]any{
		"ref": map[string]any{"type": "string", "description": "Canonical target ref."},
	}, []string{"ref"})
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func repeatRespFn(fn func(llm.Request) llm.Response, n int) []func(llm.Request) llm.Response {
	out := make([]func(llm.Request) llm.Response, n)
	for i := range out {
		out[i] = fn
	}
	return out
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
		scRes := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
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
		wfRes := sess.execTool(tripwireCtx(t), llm.ToolCallData{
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
		// the following web_fetch must skip the LLM provider and return the bounded
		// raw-content fallback instead of failing the tool call.
		scRes2 := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
			Prompt: "summarize item 2",
		})
		if scRes2.Err != nil {
			t.Fatalf("second CompleteSingleShot (fits pre-estimate): %v", scRes2.Err)
		}
		callsBeforeRefusal := providerCalls.Load()
		wfFallback := sess.execTool(tripwireCtx(t), llm.ToolCallData{
			ID:        "wf-2",
			Name:      "web_fetch",
			Type:      "function",
			Arguments: json.RawMessage(`{"url":"https://example.com/doc2","question":"what else?","intent":"Fetching doc 2"}`),
		}, "")
		if wfFallback.IsError {
			t.Fatalf("second web_fetch returned an error instead of raw fallback when RootCodeBudget exhausted: %s", wfFallback.Output)
		}
		if providerCalls.Load() != callsBeforeRefusal {
			t.Fatalf("provider called %d -> %d times despite exhausted RootCodeBudget", callsBeforeRefusal, providerCalls.Load())
		}
		var fallback map[string]any
		if err := json.Unmarshal([]byte(wfFallback.Output), &fallback); err != nil {
			t.Fatalf("second web_fetch output is not structured JSON: %v (%q)", err, wfFallback.Output)
		}
		if fallback["fallback"] != "raw" {
			t.Fatalf("fallback = %#v, want raw", fallback["fallback"])
		}
		if fallback["fallback_reason"] != "root_code_budget_exceeded" {
			t.Fatalf("fallback_reason = %#v, want root_code_budget_exceeded", fallback["fallback_reason"])
		}
		if content, _ := fallback["content"].(string); content == "" {
			t.Fatalf("fallback content = %#v, want non-empty raw content", fallback["content"])
		}
		if rawFile, _ := fallback["raw_file"].(string); rawFile == "" {
			t.Fatalf("fallback raw_file = %#v, want the fetched raw file path", fallback["raw_file"])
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
		ctx := codemode.WithRootBudget(tripwireCtx(t), budget)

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
		budget.RecordTokens(50)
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

		if _, err := sess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
			t.Fatalf("first ProcessInput: %v", err)
		}
		// 9_900 uncached + 100 output + 10_000 (0.1x of 100_000 cache read) = 20_000.
		if got := budget.Snapshot().TokensUsed; got != 20_000 {
			t.Fatalf("TokensUsed after descendant ProcessInput = %d, want 20000", got)
		}

		before := calls.Load()
		if _, err := sess.ProcessInput(tripwireCtx(t), "second turn", nil); !errors.Is(err, codemode.ErrBudgetExceeded) {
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
		budget.RecordTokens(1_000)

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

		if _, err := rootSess.ProcessInput(tripwireCtx(t), "synthesize results", nil); err != nil {
			t.Fatalf("root ProcessInput aborted after budget exhaustion: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("root model calls = %d, want 1", calls.Load())
		}
		if got := budget.Snapshot().TokensUsed; got != 1_500 {
			t.Fatalf("TokensUsed after root synthesis = %d, want 1500", got)
		}
		exhaustedReq := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		if _, err := budget.ReserveRequestTokens(&exhaustedReq, codemode.RouteOutputPolicy{MaxOutput: 10, HonorsCap: true}, false, false); !errors.Is(err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("ReserveRequestTokens after exhaustion = %v, want ErrBudgetTokensExceeded", err)
		}
	})

	t.Run("CompleteSingleShot reserves schema+MaxTokens and reconciles attempt 1 before admitting 1-shot repair under one query slot", func(t *testing.T) {
		t.Parallel()
		bigSchema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"summary": map[string]any{
					"type":        "string",
					"description": strings.Repeat("detailed schema requirement ", 40),
				},
			},
			"required": []any{"summary"},
		}

		// Case 1: Schema + MaxTokens exceeds remaining budget -> refused before provider call.
		var calls1 atomic.Int32
		client1 := llm.NewClient()
		client1.Register(&codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				calls1.Add(1)
				return llm.Response{Message: llm.Assistant(`{"summary":"ok"}`), Usage: llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}}, nil
			},
		})
		budget1 := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxLLMQueries: 2, MaxTokens: 150})
		dir1 := t.TempDir()
		sess1, err := NewSession(client1, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir1), SessionConfig{
			StateDir:       dir1,
			CodeMode:       true,
			rootCodeBudget: budget1,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession1: %v", err)
		}
		t.Cleanup(sess1.Close)
		res1 := sess1.completeSingleShot(tripwireCtx(t), singlecall.Request{
			Prompt:    "hi",
			Schema:    bigSchema,
			MaxTokens: 200,
		})
		if !errors.Is(res1.Err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("oversized schema+MaxTokens err = %v, want ErrBudgetTokensExceeded", res1.Err)
		}
		if calls1.Load() != 0 {
			t.Fatalf("provider called %d times despite schema+MaxTokens exceeding budget", calls1.Load())
		}

		// Case 2: Attempt 1 spends 100/120 tokens returning invalid JSON; repair attempt
		// needs >=40 tokens and must be blocked before calling provider, preserving attempt 1 usage.
		var calls2 atomic.Int32
		client2 := llm.NewClient()
		client2.Register(&codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				calls2.Add(1)
				return llm.Response{
					Message: llm.Assistant(`{"score":99}`),
					Usage:   llm.Usage{InputTokens: 80, OutputTokens: 20, TotalTokens: 100},
				}, nil
			},
		})
		scoreSchema := map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{"score": map[string]any{"type": "integer", "minimum": 0, "maximum": 10}},
			"required":             []any{"score"},
		}
		budget2 := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxLLMQueries: 1, MaxTokens: 120})
		dir2 := t.TempDir()
		sess2, err := NewSession(client2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir2), SessionConfig{
			StateDir:       dir2,
			CodeMode:       true,
			rootCodeBudget: budget2,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession2: %v", err)
		}
		t.Cleanup(sess2.Close)
		res2 := sess2.completeSingleShot(tripwireCtx(t), singlecall.Request{
			Prompt:           "rate",
			Schema:           scoreSchema,
			MaxTokens:        40,
			MaxSchemaRepairs: 1,
		})
		if !errors.Is(res2.Err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("post-attempt-1 repair budget err = %v, want ErrBudgetTokensExceeded", res2.Err)
		}
		if calls2.Load() != 1 {
			t.Fatalf("provider calls = %d, want 1 (repair blocked after attempt 1 reconciled 100/120 tokens)", calls2.Load())
		}
		if snap := budget2.Snapshot(); snap.LLMQueriesUsed != 1 || snap.TokensUsed != 100 {
			t.Fatalf("budget2 snapshot = %+v, want queries=1 tokens=100", snap)
		}
		if res2.Usage.TotalTokens != 100 {
			t.Fatalf("res2.Usage.TotalTokens = %d, want 100", res2.Usage.TotalTokens)
		}

		// Case 3: Attempt 1 + repair both fit in token budget under MaxLLMQueries=1 (1 logical query slot).
		var calls3 atomic.Int32
		client3 := llm.NewClient()
		client3.Register(&codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				if calls3.Add(1) == 1 {
					return llm.Response{Message: llm.Assistant(`{"score":99}`), Usage: llm.Usage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40}}, nil
				}
				return llm.Response{Message: llm.Assistant(`{"score":7}`), Usage: llm.Usage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50}}, nil
			},
		})
		budget3 := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxLLMQueries: 1, MaxTokens: 500})
		dir3 := t.TempDir()
		sess3, err := NewSession(client3, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir3), SessionConfig{
			StateDir:       dir3,
			CodeMode:       true,
			rootCodeBudget: budget3,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession3: %v", err)
		}
		t.Cleanup(sess3.Close)
		res3 := sess3.completeSingleShot(tripwireCtx(t), singlecall.Request{
			Prompt:           "rate",
			Schema:           scoreSchema,
			MaxTokens:        40,
			MaxSchemaRepairs: 1,
		})
		if res3.Err != nil {
			t.Fatalf("repaired query under MaxLLMQueries=1 failed: %v", res3.Err)
		}
		if snap := budget3.Snapshot(); snap.LLMQueriesUsed != 1 || snap.TokensUsed != 90 {
			t.Fatalf("budget3 snapshot = %+v, want queries=1 tokens=90", snap)
		}
	})

	t.Run("descendant compact_context tool charges inherited RootCodeBudget and preserves deterministic checkpoint on exhaustion", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		client := llm.NewClient()
		client.Register(&codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				calls.Add(1)
				return llm.Response{
					Message: llm.Assistant("## Summary\n- summarized"),
					Usage:   llm.Usage{InputTokens: 200, OutputTokens: 50, TotalTokens: 250},
				}, nil
			},
		})
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 100})
		budget.RecordTokens(100)

		dir := t.TempDir()
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:                dir,
			CodeMode:                true,
			TurnEndsProcess:         true,
			rootCodeBudget:          budget,
			rootCodeBudgetInherited: true,
			testOnly:                testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)

		sess.mu.Lock()
		for i := range 6 {
			sess.history = append(sess.history,
				schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("user step %d with details %s", i, strings.Repeat("x", 120)))),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("assistant step %d done", i))),
			)
		}
		sess.mu.Unlock()

		before := calls.Load()
		ok, refusal := sess.foldWithForceCompact(tripwireCtx(t), "", nil, triggerManual, false)
		if !ok || refusal != nil {
			t.Fatalf("descendant foldWithForceCompact = (ok:%v, refusal:%v), want deterministic checkpoint publish", ok, refusal)
		}
		if calls.Load() != before {
			t.Fatalf("descendant foldWithForceCompact called summarizer %d -> %d times despite exhausted inherited RootCodeBudget", before, calls.Load())
		}
		sess.mu.Lock()
		hasCheckpoint := false
		hasSummary := false
		for _, turn := range sess.history {
			if turn.Kind == schema.TurnCheckpoint {
				hasCheckpoint = true
			}
			if turn.Kind == schema.TurnSummary {
				hasSummary = true
			}
		}
		sess.mu.Unlock()
		if !hasCheckpoint || hasSummary {
			t.Fatalf("post-fold history hasCheckpoint=%v hasSummary=%v, want deterministic checkpoint preserved without LLM summary", hasCheckpoint, hasSummary)
		}
	})

	t.Run("delegate_send follow-up run reserves agent run slot while steering running delegate does not", func(t *testing.T) {
		t.Parallel()
		client := llm.NewClient()
		var delegateCallSeq atomic.Int32
		gate := make(chan struct{})
		started := make(chan struct{})
		var startOnce sync.Once
		client.Register(&codeModeCallbackAdapter{
			provider: "openai",
			handle: func(_ context.Context, req llm.Request) (llm.Response, error) {
				n := delegateCallSeq.Add(1)
				if n == 1 {
					startOnce.Do(func() { close(started) })
					<-gate
				}
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        fmt.Sprintf("dlg_comm_%d", n),
								Name:      "communicate",
								Type:      "function",
								Arguments: json.RawMessage(`{"message":"delegate done"}`),
							},
						}},
					},
					Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					Usage:  llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
				}, nil
			},
		})
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{
			MaxAgentRuns: 1,
			MaxTokens:    100_000,
		})
		dir := t.TempDir()
		sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:         dir,
			CodeMode:         true,
			MaxSubagentDepth: 2,
			rootCodeBudget:   budget,
			testOnly:         testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() {
			select {
			case <-gate:
			default:
				close(gate)
			}
			sess.Close()
		})

		ctx := tripwireCtx(t)
		created := sess.createDelegate(ctx, delegateArgs{Task: "first task", DelegationAllowance: new(0)})
		if created.Err != nil {
			t.Fatalf("createDelegate: %v", created.Err)
		}
		if snap := budget.Snapshot(); snap.AgentRunsUsed != 1 {
			t.Fatalf("AgentRunsUsed after create = %d, want 1", snap.AgentRunsUsed)
		}
		<-started

		// Steering an already-running delegate must succeed without consuming another agent-run slot.
		steered := (delegateRuntime{owner: sess}).send(ctx, created.DelegateID, "keep going", 0).result
		if steered.Err != nil || steered.Action != "steered" {
			t.Fatalf("steering running delegate = %+v, want Action=steered nil err", steered)
		}
		if snap := budget.Snapshot(); snap.AgentRunsUsed != 1 {
			t.Fatalf("AgentRunsUsed after steering = %d, want 1", snap.AgentRunsUsed)
		}

		close(gate)
		child := sess.subagents.get(created.ChildSessionID)
		child.mu.Lock()
		done := child.done
		child.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("delegate run did not finish: %v", ctx.Err())
		}
		testwait.Until(t, "delegate reaches idle", func() bool {
			for _, row := range delegateRowsForSession(sess, true) {
				if row.snapshot.id == created.DelegateID {
					return row.snapshot.phase == "idle"
				}
			}
			return false
		})

		// Follow-up delegate_send starts a second run and must be refused under MaxAgentRuns=1.
		followUp := (delegateRuntime{owner: sess}).send(ctx, created.DelegateID, "second task", 0).result
		if !errors.Is(followUp.Err, codemode.ErrBudgetAgentRunsExceeded) {
			t.Fatalf("follow-up delegate_send err = %v (action=%q), want ErrBudgetAgentRunsExceeded", followUp.Err, followUp.Action)
		}
	})

	t.Run("resuming a saved CodeMode session with ToolModeDirect creates no root budget", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		const sid = "02wMz5Txv1C3Hut0M8GCeF"
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        sid,
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Config:    schema.ConfigSnapshot{CodeMode: true, ToolMode: ToolModeHybrid},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		meta, err := schema.LoadSessionMeta(stateDir, sid)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai"))
		restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), meta, RestoreSessionConfig{
			StateDir:       stateDir,
			ToolMode:       ToolModeDirect,
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		t.Cleanup(restored.Close)
		if restored.rootCodeBudget != nil {
			t.Fatalf("restored ToolModeDirect session created non-nil rootCodeBudget %+v, want nil", restored.rootCodeBudget.Snapshot())
		}
	})
}

func TestRootCodeBudget_ClampsCompletionAllowance(t *testing.T) {
	t.Parallel()

	t.Run("descendant model round clamps MaxTokens to remaining room", func(t *testing.T) {
		t.Parallel()
		const budgetMax int64 = 1_000
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: budgetMax})
		budget.RecordTokens(900)
		sess := newSession(t, withConfig(SessionConfig{
			rootCodeBudget:          budget,
			rootCodeBudgetInherited: true,
			testOnly:                testConfig{skipGitSnapshot: true},
		}))
		req := llm.Request{Provider: "openai", Model: "gpt-5.2", Messages: []llm.Message{llm.User("hello")}}
		promptEst := codemode.EstimateLLMRequestTokens(req)
		finish, err := sess.beginModelBudget(context.Background(), &req)
		if err != nil {
			t.Fatalf("beginModelBudget: %v", err)
		}
		want := 100 - promptEst
		if req.MaxTokens == nil || int64(*req.MaxTokens) != want {
			t.Fatalf("req.MaxTokens = %v, want clamped %d", req.MaxTokens, want)
		}
		finish(llm.Usage{InputTokens: 20, OutputTokens: 30, TotalTokens: 50})
		if got := budget.Snapshot().TokensUsed; got != 950 {
			t.Fatalf("TokensUsed = %d, want 950", got)
		}
	})

	t.Run("descendant model round rejects when prompt leaves no completion room", func(t *testing.T) {
		t.Parallel()
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 10})
		budget.RecordTokens(10)
		sess := newSession(t, withConfig(SessionConfig{
			rootCodeBudget:          budget,
			rootCodeBudgetInherited: true,
			testOnly:                testConfig{skipGitSnapshot: true},
		}))
		req := llm.Request{Messages: []llm.Message{llm.User("hello world")}}
		if _, err := sess.beginModelBudget(context.Background(), &req); !errors.Is(err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("beginModelBudget err = %v, want ErrBudgetTokensExceeded", err)
		}
		if req.MaxTokens != nil {
			t.Fatalf("req.MaxTokens after refusal = %v, want untouched nil", req.MaxTokens)
		}
	})

	t.Run("root synthesis round leaves MaxTokens untouched and records spend", func(t *testing.T) {
		t.Parallel()
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 1_000})
		sess := newSession(t, withConfig(SessionConfig{
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		}))
		req := llm.Request{Messages: []llm.Message{llm.User("synthesize")}}
		finish, err := sess.beginModelBudget(context.Background(), &req)
		if err != nil {
			t.Fatalf("beginModelBudget: %v", err)
		}
		if req.MaxTokens != nil {
			t.Fatalf("root round MaxTokens = %v, want untouched nil", req.MaxTokens)
		}
		finish(llm.Usage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50})
		snap := budget.Snapshot()
		if snap.TokensUsed != 50 || snap.LLMQueriesUsed != 0 {
			t.Fatalf("snapshot = %+v, want used=50 queries=0", snap)
		}
	})

	t.Run("web_fetch summarizer clamps cheap request MaxTokens", func(t *testing.T) {
		t.Parallel()
		const remaining int64 = 100
		var maxSeen, estSeen atomic.Int64
		maxSeen.Store(-1)
		adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
			if req.MaxTokens != nil {
				maxSeen.Store(int64(*req.MaxTokens))
			}
			estSeen.Store(codemode.EstimateLLMRequestTokens(req))
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("concise answer"),
				Usage:    llm.Usage{InputTokens: 15, OutputTokens: 5, TotalTokens: 20},
			}
		})
		client := llm.NewClient()
		client.Register(adapter)
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 1_000})
		budget.RecordTokens(1_000 - remaining)
		dir := t.TempDir()
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		sess.httpClient = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("example fetched body")),
				}, nil
			}),
		}

		if _, err := sess.webFetch(tripwireCtx(t), "https://example.com/doc", "what is here?"); err != nil {
			t.Fatalf("webFetch: %v", err)
		}
		maxOut, est := maxSeen.Load(), estSeen.Load()
		if maxOut <= 0 {
			t.Fatalf("dispatched cheap MaxTokens = %d, want a positive completion clamp", maxOut)
		}
		if est+maxOut != remaining {
			t.Fatalf("dispatched cheap MaxTokens = %d with prompt estimate %d, want to fill remaining %d", maxOut, est, remaining)
		}
	})

	t.Run("descendant compaction summarization clamps dispatched MaxTokens", func(t *testing.T) {
		t.Parallel()
		const remaining int64 = 1_000
		var maxSeen, estSeen atomic.Int64
		maxSeen.Store(-1)
		adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
			if req.MaxTokens != nil {
				maxSeen.Store(int64(*req.MaxTokens))
			}
			estSeen.Store(codemode.EstimateLLMRequestTokens(req))
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("## Progress\n- Key progress preserved"),
				Usage:    llm.Usage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40},
			}
		})
		client := llm.NewClient()
		client.Register(adapter)
		prof := NewOpenAIProfile("gpt-5.2")
		cm := contextmgr.NewManager(prof, client, cheapmodel.New(client))
		cm.PreserveRecentTurns = 2
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 10_000})
		budget.RecordTokens(10_000 - remaining)
		ctx := codemode.WithRootBudget(tripwireCtx(t), budget)
		turns := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("initial task details 1")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step one")),
			schema.NewTurn(schema.TurnUserInput, llm.User("follow up details 2")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step two")),
			schema.NewTurn(schema.TurnUserInput, llm.User("follow up details 3")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("completed step three")),
		}
		if ok := cm.ForceCompact(ctx, &turns, "", func(events.EventKind, events.EventData) {}); !ok {
			t.Fatal("ForceCompact returned false, want true")
		}
		maxOut, est := maxSeen.Load(), estSeen.Load()
		if maxOut <= 0 {
			t.Fatalf("dispatched summarization MaxTokens = %d, want a positive completion clamp", maxOut)
		}
		if est+maxOut != remaining {
			t.Fatalf("dispatched summarization MaxTokens = %d with prompt estimate %d, want to fill remaining %d", maxOut, est, remaining)
		}
	})
}

func TestRootCodeBudget_CodexUncappedRoute(t *testing.T) {
	t.Parallel()

	codexProfile := func(t *testing.T) *provider.Profile {
		t.Helper()
		res, err := llm.EmbeddedRegistry().Resolve("openai-codex/gpt-5.6")
		if err != nil {
			t.Fatalf("resolve openai-codex/gpt-5.6: %v", err)
		}
		return provider.FromResolved(res, llm.EmbeddedRegistry())
	}
	codexCalls := func(calls *atomic.Int32) func(context.Context, llm.Request) (llm.Response, error) {
		return func(_ context.Context, req llm.Request) (llm.Response, error) {
			calls.Add(1)
			return llm.Response{
				Provider: "openai-codex",
				Model:    req.Model,
				Message:  llm.Assistant(`{"ok":true}`),
				Usage:    llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			}, nil
		}
	}

	t.Run("singlecall refuses before dispatch when remaining is below the route output ceiling", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		client := llm.NewClient()
		client.Register(&codeModeCallbackAdapter{provider: "openai-codex", handle: codexCalls(&calls)})
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 100})
		dir := t.TempDir()
		sess, err := NewSession(client, codexProfile(t), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			CodeMode:       true,
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)

		res := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
			Prompt: "return an object",
			Schema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":             []any{"ok"},
			},
		})
		if !errors.Is(res.Err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("Err = %v, want ErrBudgetTokensExceeded", res.Err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("provider calls = %d, want 0", got)
		}
	})

	t.Run("singlecall dispatches when the full ceiling fits and reconciles actual spend", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		var dispatchedMax atomic.Int64
		dispatchedMax.Store(-1)
		client := llm.NewClient()
		client.Register(&codeModeCallbackAdapter{
			provider: "openai-codex",
			handle: func(ctx context.Context, req llm.Request) (llm.Response, error) {
				if req.MaxTokens != nil {
					dispatchedMax.Store(int64(*req.MaxTokens))
				}
				return codexCalls(&calls)(ctx, req)
			},
		})
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 200_000})
		dir := t.TempDir()
		sess, err := NewSession(client, codexProfile(t), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			CodeMode:       true,
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)

		res := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{Prompt: "hello"})
		if res.Err != nil {
			t.Fatalf("completeSingleShot: %v", res.Err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("provider calls = %d, want 1", got)
		}
		if got := dispatchedMax.Load(); got != int64(singlecall.MaxOutputTokensCap) {
			t.Fatalf("dispatched MaxTokens = %d, want unclamped %d", got, singlecall.MaxOutputTokensCap)
		}
		if snap := budget.Snapshot(); snap.TokensUsed != 15 || snap.TokensReserved != 0 {
			t.Fatalf("snapshot after reconcile = %+v, want used=15 reserved=0", snap)
		}
	})

	t.Run("descendant model round after fallback to codex rejects below the codex ceiling", func(t *testing.T) {
		t.Parallel()
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 100})
		sess := newSession(t, withConfig(SessionConfig{
			rootCodeBudget:          budget,
			rootCodeBudgetInherited: true,
			testOnly:                testConfig{skipGitSnapshot: true},
		}))
		if p := sess.currentProfile(); p == nil || p.ID() != "openai" || p.Model() != "gpt-5.2" {
			t.Fatalf("fixture session profile = %v, want openai/gpt-5.2", p)
		}
		req := llm.Request{
			Provider: "openai-codex",
			Model:    "gpt-5.6",
			Messages: []llm.Message{llm.User("hello")},
		}
		if _, err := sess.beginModelBudget(context.Background(), &req); !errors.Is(err, codemode.ErrBudgetTokensExceeded) {
			t.Fatalf("beginModelBudget err = %v, want ErrBudgetTokensExceeded", err)
		}
		if req.MaxTokens != nil {
			t.Fatalf("req.MaxTokens after refusal = %v, want untouched nil", req.MaxTokens)
		}
	})

	t.Run("root synthesis exemption records codex spend without refusing", func(t *testing.T) {
		t.Parallel()
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 50})
		budget.RecordTokens(50)
		sess := newSession(t, withConfig(SessionConfig{
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		}))
		req := llm.Request{
			Provider: "openai-codex",
			Model:    "gpt-5.6",
			Messages: []llm.Message{llm.User("synthesize")},
		}
		finish, err := sess.beginModelBudget(context.Background(), &req)
		if err != nil {
			t.Fatalf("beginModelBudget on root synthesis: %v", err)
		}
		if req.MaxTokens != nil {
			t.Fatalf("root synthesis req.MaxTokens = %v, want untouched nil", req.MaxTokens)
		}
		finish(llm.Usage{TotalTokens: 20})
		if got := budget.Snapshot().TokensUsed; got != 70 {
			t.Fatalf("TokensUsed = %d, want 70", got)
		}
	})

	t.Run("web_fetch on codex routes falls back to raw content below the ceiling", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		client := llm.NewClient()
		client.Register(&codeModeCallbackAdapter{provider: "openai-codex", handle: codexCalls(&calls)})
		budget := codemode.NewRootCodeBudget(codemode.BudgetConfig{MaxTokens: 1_000})
		dir := t.TempDir()
		sess, err := NewSession(client, codexProfile(t), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			rootCodeBudget: budget,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)
		sess.httpClient = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("example fetched body")),
				}, nil
			}),
		}

		result, err := sess.webFetch(tripwireCtx(t), "https://example.com/doc", "what is here?")
		if err != nil {
			t.Fatalf("webFetch: %v", err)
		}
		fallback, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("webFetch result = %#v, want a fallback map", result)
		}
		if fallback["fallback_reason"] != "root_code_budget_exceeded" {
			t.Fatalf("fallback_reason = %#v, want root_code_budget_exceeded", fallback["fallback_reason"])
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("provider calls = %d, want 0", got)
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

	// 1. Two concurrent identical simple-schema calls share 1 outbound fast-tier request + lossless coercion.
	resCh := make(chan codemode.BridgeLLMResult, 2)
	for i := range 2 {
		go func(i int) {
			resCh <- host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{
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
	rNoCache := host.LLMQuery(tripwireCtx(t), codemode.BridgeLLMRequest{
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
	finalCalls := callNum
	mu.Unlock()
	if finalCalls != 4 {
		t.Fatalf("total outbound calls = %d, want 4 (1 dedup + 1 nocache + 2 repair)", finalCalls)
	}
}

func TestRunCode_LLMQueryOutputTruncationBillsUsageSkipsCacheAndRetriesFresh(t *testing.T) {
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
	if snap := sess.rootCodeBudget.Snapshot(); snap.LLMQueriesUsed != 1 || snap.TokensUsed != 34 {
		t.Fatalf("RootCodeBudget after truncated reply = %+v, want queries=1 tokens=34", snap)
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
		t.Fatalf("outbound requests = %d, want 2 (the truncated reply must not be cached)", outbound)
	}
	if snap := sess.rootCodeBudget.Snapshot(); snap.LLMQueriesUsed != 2 || snap.TokensUsed != 69 {
		t.Fatalf("RootCodeBudget after retry = %+v, want queries=2 tokens=69", snap)
	}
}
