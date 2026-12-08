package codemode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
)

type stubBridgeHost struct {
	execTool       func(ctx context.Context, req BridgeToolRequest) BridgeToolResult
	artifactOp     func(ctx context.Context, req BridgeArtifactRequest) (any, error)
	llmQuery       func(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult
	agentRun       func(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error)
	agentSpawn     func(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error)
	agentWait      func(ctx context.Context, id string) (BridgeAgentResult, error)
	agentStop      func(ctx context.Context, id string) (any, error)
	agentSend      func(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error)
	onPhase        func(phase string, timestampMS int64)
	onLog          func(message, phase string)
	retainArtifact func(data []byte) (string, error)
}

func (h *stubBridgeHost) ExecTool(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
	if h.execTool != nil {
		return h.execTool(ctx, req)
	}
	return BridgeToolResult{OK: true, Value: map[string]any{"ok": true}}
}

func (h *stubBridgeHost) ArtifactOp(ctx context.Context, req BridgeArtifactRequest) (any, error) {
	if h.artifactOp != nil {
		return h.artifactOp(ctx, req)
	}
	return nil, errors.New("unsupported")
}

func (h *stubBridgeHost) LLMQuery(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult {
	if h.llmQuery != nil {
		return h.llmQuery(ctx, req)
	}
	return BridgeLLMResult{Text: "ok"}
}

func (h *stubBridgeHost) AgentRun(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error) {
	if h.agentRun != nil {
		return h.agentRun(ctx, req)
	}
	return BridgeAgentResult{}, ErrAgentsUnavailable
}

func (h *stubBridgeHost) AgentSpawn(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error) {
	if h.agentSpawn != nil {
		return h.agentSpawn(ctx, req)
	}
	return BridgeAgentSpawnResult{}, ErrAgentsUnavailable
}

func (h *stubBridgeHost) AgentWait(ctx context.Context, id string) (BridgeAgentResult, error) {
	if h.agentWait != nil {
		return h.agentWait(ctx, id)
	}
	return BridgeAgentResult{}, ErrAgentsUnavailable
}

func (h *stubBridgeHost) AgentStop(ctx context.Context, id string) (any, error) {
	if h.agentStop != nil {
		return h.agentStop(ctx, id)
	}
	return nil, ErrAgentsUnavailable
}

func (h *stubBridgeHost) AgentSend(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
	if h.agentSend != nil {
		return h.agentSend(ctx, req)
	}
	return BridgeAgentResult{}, ErrAgentsUnavailable
}

func (h *stubBridgeHost) OnPhase(phase string, timestampMS int64) {
	if h.onPhase != nil {
		h.onPhase(phase, timestampMS)
	}
}

func (h *stubBridgeHost) OnLog(message, phase string) {
	if h.onLog != nil {
		h.onLog(message, phase)
	}
}

func (h *stubBridgeHost) RetainArtifact(data []byte) (string, error) {
	if h.retainArtifact != nil {
		return h.retainArtifact(data)
	}
	return "artifact:0123456789abcdef0123456789abcdef", nil
}

// spawnScriptedWorker launches an in-process pipe worker whose cell loop is
// driven by script(epoch, evalFrame, reader, writeFrame).
func spawnScriptedWorker(buildID string, script func(epoch uint64, evalFrame codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error)) *execenv.PipeHandle {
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
		PID:    1001,
		Wait: func() (int, error) {
			<-exited
			return 0, nil
		},
		Kill: kill,
	}
}

// Review Focus #2: fast call rejects while slow mock tool + mock llm.query are
// mid-flight; both sibling contexts must cancel and join before ExecuteCell
// returns, with goleak reporting zero leaked goroutines.
func TestCodeModeBridge_PromiseAllEarlyRejectCancelsAndJoinsSlowSiblings(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	slowToolStarted := make(chan struct{})
	slowLLMStarted := make(chan struct{})
	var slowToolCanceled atomic.Bool
	var slowToolJoined atomic.Bool
	var slowLLMCanceled atomic.Bool
	var slowLLMJoined atomic.Bool

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "bridge-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("bridge-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				// Mirror real worker.go readLoop so unbuffered io.Pipe writes
				// from the host never deadlock while the script awaits milestones.
				fastReplied := make(chan struct{})
				readDone := make(chan struct{})
				go func() {
					defer close(readDone)
					for {
						respFrame, err := fr.ReadFrame()
						if err != nil {
							return
						}
						if respFrame.Type == codemodewire.FrameHostResponse && respFrame.ReqID == "hc_fast" {
							close(fastReplied)
							return
						}
					}
				}()

				// Emit 3 concurrent host_call frames (simulating Promise.all([fastFail(), slowTool(), slowLLM()])).
				hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_fast", codemodewire.HostCallPayload{
					Method: "tool",
					Args:   json.RawMessage(`{"name":"fast_fail","args":{}}`),
				})
				hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_slow_tool", codemodewire.HostCallPayload{
					Method: "tool",
					Args:   json.RawMessage(`{"name":"slow_tool","args":{}}`),
				})
				hc3, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_slow_llm", codemodewire.HostCallPayload{
					Method: "llm_query",
					Args:   json.RawMessage(`{"prompt":"slow query"}`),
				})
				_ = send(hc1)
				_ = send(hc2)
				_ = send(hc3)

				// Wait until slow siblings are actually mid-flight on the host, and read fast_fail's rejection.
				<-slowToolStarted
				<-slowLLMStarted
				<-fastReplied
				<-readDone
				// Immediately settle the cell with early rejection from Promise.all.
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:        false,
					ErrorCode: codemodewire.ErrCodeRuntime,
					Error:     "ToolError: fast failure",
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	host := &stubBridgeHost{
		execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
			if req.Name == "fast_fail" {
				return BridgeToolResult{
					OK:           false,
					ErrorCode:    "tool_error",
					ErrorMessage: "fast failure",
					Record:       schema.CodeToolCallRecord{Tool: "fast_fail", OK: false, ErrorCode: "tool_error"},
				}
			}
			close(slowToolStarted)
			<-ctx.Done()
			slowToolCanceled.Store(true)
			// Simulate bounded cleanup work after cancel to prove ExecuteCell joins before returning.
			time.Sleep(15 * time.Millisecond)
			slowToolJoined.Store(true)
			return BridgeToolResult{OK: false, ErrorCode: "canceled", ErrorMessage: ctx.Err().Error()}
		},
		llmQuery: func(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult {
			close(slowLLMStarted)
			<-ctx.Done()
			slowLLMCanceled.Store(true)
			time.Sleep(15 * time.Millisecond)
			slowLLMJoined.Store(true)
			return BridgeLLMResult{Err: ctx.Err()}
		},
	}

	lease, err := pool.Acquire(context.Background(), "sess-early-reject")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-1",
		CellGen: 1,
		Code:    "await Promise.all([tools.fast_fail(), tools.slow_tool(), llm.query('slow')])",
		Lease:   lease,
		Host:    host,
		Catalog: NewCatalog([]CatalogEntry{
			{CanonicalName: "fast_fail", NormalizedName: "fast_fail"},
			{CanonicalName: "slow_tool", NormalizedName: "slow_tool"},
		}),
	})

	if res.OK {
		t.Fatal("expected cell to fail on Promise.all early rejection")
	}
	if !slowToolCanceled.Load() || !slowToolJoined.Load() {
		t.Fatalf("slow tool state: canceled=%v joined=%v, want both true before return", slowToolCanceled.Load(), slowToolJoined.Load())
	}
	if !slowLLMCanceled.Load() || !slowLLMJoined.Load() {
		t.Fatalf("slow llm state: canceled=%v joined=%v, want both true before return", slowLLMCanceled.Load(), slowLLMJoined.Load())
	}
}

func TestCodeModeBridge_IngressCapsAndArtifactOverflow(t *testing.T) {
	t.Parallel()

	t.Run("output exceeding 8 MiB drops excess with truncation marker and surfaces retention failure", func(t *testing.T) {
		t.Parallel()
		chunk := strings.Repeat("a", 256<<10) // 256 KiB
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "cap-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("cap-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					// Stream 10 MiB (> 8 MiB cap).
					for range 40 {
						out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
							Channel: "text",
							Data:    chunk,
						})
						_ = send(out)
					}
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK: true,
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		var retainedLen int
		host := &stubBridgeHost{
			retainArtifact: func(data []byte) (string, error) {
				retainedLen = len(data)
				return "", errors.New("quota exceeded")
			},
		}

		lease, err := pool.Acquire(context.Background(), "sess-cap")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:          "cell-cap",
			CellGen:         1,
			Code:            "for (let i = 0; i < 40; i++) text(chunk);",
			MaxOutputTokens: 200,
			Lease:           lease,
			Host:            host,
		})

		if !res.OK {
			t.Fatalf("expected cell OK, got err=%q", res.ErrorMessage)
		}
		if !res.OutputCappedAtIngress {
			t.Fatal("expected OutputCappedAtIngress=true for >8 MiB output")
		}
		if retainedLen > DefaultMaxUncompressedOutputBytes {
			t.Fatalf("retained bytes = %d, want <= %d (8 MiB ingress cap)", retainedLen, DefaultMaxUncompressedOutputBytes)
		}
		if !res.RetentionFailed {
			t.Fatal("expected RetentionFailed=true when RetainArtifact returns error")
		}
		if len(res.Output) > 4096 {
			t.Fatalf("projected output len = %d, expected bounded by max_output_tokens=200", len(res.Output))
		}
	})

	t.Run("calling image() twice rejects second call with LimitError", func(t *testing.T) {
		t.Parallel()
		var firstResp, secondResp codemodewire.HostResponsePayload

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "img-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("img-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					// Fetch two media items via read_file tool calls.
					readMedia := func(reqID, path string) string {
						hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, reqID, codemodewire.HostCallPayload{
							Method: "tool",
							Args:   json.RawMessage(`{"name":"read_file","args":{"file_path":"` + path + `"}}`),
						})
						_ = send(hc)
						rf, _ := fr.ReadFrame()
						var hr codemodewire.HostResponsePayload
						_ = codemodewire.DecodePayload(rf, &hr)
						var desc struct {
							MediaRef string `json:"mediaRef"` //nolint:tagliatelle // JS media descriptor contract is camelCase
						}
						_ = json.Unmarshal(hr.Result, &desc)
						return desc.MediaRef
					}

					ref1 := readMedia("hc_read1", "a.png")
					ref2 := readMedia("hc_read2", "b.png")

					// Call image(ref1) -> expect OK.
					img1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_img1", codemodewire.HostCallPayload{
						Method: "image",
						Args:   json.RawMessage(`{"mediaRef":"` + ref1 + `"}`),
					})
					_ = send(img1)
					rf1, _ := fr.ReadFrame()
					_ = codemodewire.DecodePayload(rf1, &firstResp)

					// Call image(ref2) -> expect LimitError.
					img2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_img2", codemodewire.HostCallPayload{
						Method: "image",
						Args:   json.RawMessage(`{"mediaRef":"` + ref2 + `"}`),
					})
					_ = send(img2)
					rf2, _ := fr.ReadFrame()
					_ = codemodewire.DecodePayload(rf2, &secondResp)

					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK: true,
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		host := &stubBridgeHost{
			execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
				var args struct {
					FilePath string `json:"file_path"`
				}
				_ = json.Unmarshal(req.Args, &args)
				return BridgeToolResult{
					OK: true,
					Media: &BridgeMedia{
						Data:       []byte("PNGDATA-" + args.FilePath),
						MediaType:  "image/png",
						SourcePath: args.FilePath,
					},
					Value:  map[string]any{"text": "image loaded"},
					Record: schema.CodeToolCallRecord{Tool: "read_file", OK: true},
				}
			},
		}

		lease, err := pool.Acquire(context.Background(), "sess-img")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:  "cell-img",
			CellGen: 1,
			Code:    "image(a); image(b);",
			Lease:   lease,
			Host:    host,
			Catalog: NewCatalog([]CatalogEntry{{CanonicalName: "read_file", NormalizedName: "read_file"}}),
		})

		if !firstResp.OK {
			t.Fatalf("first image() failed: %+v", firstResp)
		}
		if secondResp.OK || secondResp.Error == nil || secondResp.Error.Name != "LimitError" {
			t.Fatalf("second image() response = %+v, want LimitError", secondResp)
		}
		if res.ForwardedMedia == nil || res.ForwardedMedia.SourcePath != "a.png" {
			t.Fatalf("ForwardedMedia = %+v, want a.png", res.ForwardedMedia)
		}
	})
}

func TestCodeModeBridge_CPUPermitHandoffAndPauseableTimer(t *testing.T) {
	t.Parallel()

	clk := agenttest.NewFakeClockAt(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC))
	agentStarted := make(chan struct{})
	releaseAgent := make(chan struct{})

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1, // Strict 1 CPU permit to prove VM-suspension handoff!
		MaxLiveWorkers: 2,
		BuildID:        "cpu-test",
		Clock:          clk,
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("cpu-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_agent", codemodewire.HostCallPayload{
					Method: "agent_run",
					Args:   json.RawMessage(`{"prompt":"child task"}`),
				})
				_ = send(hc)
				rf, err := fr.ReadFrame()
				if err != nil {
					return
				}
				var hr codemodewire.HostResponsePayload
				_ = codemodewire.DecodePayload(rf, &hr)
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:         hr.OK,
					ResultText: "done",
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	host := &stubBridgeHost{
		agentRun: func(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error) {
			close(agentStarted)
			<-releaseAgent
			return BridgeAgentResult{DelegateID: "dlg_1", Status: "completed", Text: "child ok"}, nil
		},
	}

	parentLease, err := pool.Acquire(context.Background(), "parent")
	if err != nil {
		t.Fatalf("Acquire(parent): %v", err)
	}
	defer parentLease.Release()

	doneCh := make(chan CellResult, 1)
	go func() {
		doneCh <- ExecuteCell(context.Background(), CellRequest{
			CellID:    "cell-parent",
			CellGen:   1,
			Code:      "await agents.run({prompt: 'child task'})",
			TimeoutMS: 5_000, // 5s timeout
			Lease:     parentLease,
			Host:      host,
			Clock:     clk,
		})
	}()

	<-agentStarted

	// While parent is awaiting agent_run, parent MUST have released its CPU permit
	// so a child worker can acquire the sole CPU permit without deadlocking!
	childCtx, childCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer childCancel()
	childLease, err := pool.Acquire(childCtx, "child")
	if err != nil {
		t.Fatalf("child Acquire failed while parent suspended on agent_run (CPU permit not handed off): %v", err)
	}
	childLease.Release()

	// Advance fake clock past the 5s cell timeout while agent_run is active:
	// timer MUST stay paused while child delegate runs!
	clk.Advance(60 * time.Second)
	close(releaseAgent)

	res := <-doneCh
	if !res.OK {
		t.Fatalf("parent cell failed despite timer pause during agent_run: status=%s err=%s", res.Status, res.ErrorMessage)
	}
}

func TestCodeModeBridge_BlobCheckpointAndPrivateTaint(t *testing.T) {
	t.Parallel()

	t.Run("stages blobs and rewrites worker blob IDs to daemon SHA-256 hashes", func(t *testing.T) {
		t.Parallel()
		ws := NewWorkspaceStore("")
		blobData := strings.Repeat("Z", 300_000)

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "blob-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("blob-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					ch1, _ := codemodewire.NewFrame(codemodewire.FrameBlobChunk, epoch, eval.CellGen, eval.ReqID, codemodewire.BlobChunkPayload{
						BlobID:     "blob_1_0",
						Kind:       "string",
						Seq:        0,
						DataBase64: base64.StdEncoding.EncodeToString([]byte(blobData[:150_000])),
						TotalBytes: len(blobData),
						EOF:        false,
					})
					ch2, _ := codemodewire.NewFrame(codemodewire.FrameBlobChunk, epoch, eval.CellGen, eval.ReqID, codemodewire.BlobChunkPayload{
						BlobID:     "blob_1_0",
						Kind:       "string",
						Seq:        1,
						DataBase64: base64.StdEncoding.EncodeToString([]byte(blobData[150_000:])),
						TotalBytes: len(blobData),
						EOF:        true,
					})
					_ = send(ch1)
					_ = send(ch2)
					snap := json.RawMessage(`{"schema_version":1,"bindings":[["big",{"$t":"blob","blob_id":"blob_1_0","kind":"string"}]],"blobs":[{"id":"blob_1_0","kind":"string","bytes":300000}]}`)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:                true,
						WorkspaceSnapshot: snap,
						BlobIDs:           []string{"blob_1_0"},
						Manifest:          []codemodewire.ManifestEntry{{Name: "big", Type: "string"}},
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-blob")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:    "cell-blob",
			CellGen:   1,
			Code:      "store('big', 'Z'.repeat(300000))",
			Lease:     lease,
			Workspace: ws,
			Host:      &stubBridgeHost{},
		})

		if !res.OK || res.WorkspaceGenID == "" {
			t.Fatalf("expected staged WorkspaceGenID, got ok=%v gen=%q err=%q", res.OK, res.WorkspaceGenID, res.ErrorMessage)
		}
		snap, hashes, err := ws.LoadGenerationWithBlobs(res.WorkspaceGenID)
		if err != nil {
			t.Fatalf("LoadGenerationWithBlobs: %v", err)
		}
		if len(hashes) != 1 || ValidateBlobHash(hashes[0]) != nil {
			t.Fatalf("expected 1 valid SHA-256 blob hash, got %v", hashes)
		}
		if strings.Contains(string(snap), "blob_1_0") || !strings.Contains(string(snap), hashes[0]) {
			t.Fatalf("snapshot did not rewrite worker blob ID to daemon hash %s: %s", hashes[0], string(snap))
		}

		// BuildInitOptions must load staged head and stream the blob back cleanly.
		initOpts, err := BuildInitOptions(ws)
		if err != nil {
			t.Fatalf("BuildInitOptions: %v", err)
		}
		if len(initOpts.Payload.BlobIDs) != 1 || initOpts.Payload.BlobIDs[0] != hashes[0] {
			t.Fatalf("init BlobIDs = %v, want [%s]", initOpts.Payload.BlobIDs, hashes[0])
		}
		var streamed []byte
		if err := initOpts.StreamBlobs(context.Background(), func(f codemodewire.Frame) error {
			var ch codemodewire.BlobChunkPayload
			if err := codemodewire.DecodePayload(f, &ch); err != nil {
				return err
			}
			part, err := base64.StdEncoding.DecodeString(ch.DataBase64)
			if err != nil {
				return err
			}
			streamed = append(streamed, part...)
			return nil
		}, 1); err != nil {
			t.Fatalf("StreamBlobs: %v", err)
		}
		if string(streamed) != blobData {
			t.Fatalf("streamed blob len = %d, want %d", len(streamed), len(blobData))
		}
	})

	t.Run("PrivateEvidence taint suppresses checkpoint staging", func(t *testing.T) {
		t.Parallel()
		ws := NewWorkspaceStore("")
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "taint-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("taint-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_priv", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"secret_tool","args":{}}`),
					})
					_ = send(hc)
					_, _ = fr.ReadFrame()
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:                true,
						WorkspaceSnapshot: json.RawMessage(`{"schema_version":1,"bindings":[]}`),
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		host := &stubBridgeHost{
			execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
				return BridgeToolResult{
					OK:              true,
					PrivateEvidence: true,
					Value:           map[string]any{"secret": "x"},
				}
			},
		}

		lease, err := pool.Acquire(context.Background(), "sess-taint")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:    "cell-taint",
			CellGen:   1,
			Code:      "await tools.secret_tool()",
			Lease:     lease,
			Workspace: ws,
			Host:      host,
			Catalog:   NewCatalog([]CatalogEntry{{CanonicalName: "secret_tool", NormalizedName: "secret_tool"}}),
		})
		if !res.PrivateTainted {
			t.Fatal("expected PrivateTainted=true")
		}
		if res.WorkspaceGenID != "" {
			t.Fatalf("tainted cell must not stage checkpoint, got WorkspaceGenID=%q", res.WorkspaceGenID)
		}
	})
}

func TestBootstrapJS_Embedded(t *testing.T) {
	t.Parallel()
	js := BootstrapJS()
	if strings.TrimSpace(js) == "" {
		t.Fatal("BootstrapJS() must be non-empty")
	}
	for _, sym := range []string{
		"ToolError",
		"SchemaValidationError",
		"LimitError",
		"artifacts",
		"llm",
		"agents",
		"chunks",
		"lines",
		"grepLines",
		"phase",
		"log",
		"pipeline",
		"parallel",
		"image",
	} {
		if !strings.Contains(js, sym) {
			t.Fatalf("BootstrapJS() missing expected symbol %q", sym)
		}
	}
}

// Review Fix 1 (Critical): a runaway worker flooding >64 cell_output frames
// while ignoring cancel_cell must not deadlock the reader goroutine at the
// settlement fence when frameCh (cap 32) fills up.
func TestCodeModeBridge_FloodingWorkerTimeoutDoesNotDeadlockSettlementFence(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "flood-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("flood-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				// Flood 128 frames (> frameCh capacity 32) while completely
				// ignoring cancel_cell, simulating a synchronous print loop.
				for i := range 128 {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "log",
						Data:    "flood-line",
					})
					if err := send(out); err != nil {
						return
					}
					if i == 127 {
						// Keep flooding until the host kills/closes our pipe.
						for {
							if err := send(out); err != nil {
								return
							}
						}
					}
				}
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-flood")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:    "cell-flood",
		CellGen:   1,
		Code:      "while (true) { print('flood'); }",
		TimeoutMS: 40,
		Limits: CellLimits{
			CancelDrainTimeout: 40 * time.Millisecond,
		},
		Lease: lease,
		Host:  &stubBridgeHost{},
	})

	if res.OK || res.Status != "timeout" {
		t.Fatalf("expected timeout result, got ok=%v status=%q err=%q", res.OK, res.Status, res.ErrorMessage)
	}
	if !res.DiscardWorker {
		t.Fatal("expected unresponsive flooding worker to be discarded")
	}
}

// Review Fix 2 (Important): max_output_tokens must be clamped to
// MaxCellOutputTokens (16_000) and any smaller MaxOutputChars cap must be
// honored, overflowing excess output into artifactstore instead of bypassing caps.
func TestCodeModeBridge_MaxOutputTokensClampedAndRespectsMaxOutputChars(t *testing.T) {
	t.Parallel()

	bigOutput := strings.Repeat("B", 200<<10) // 200 KiB > 16_000*4 (64 KiB)
	makePool := func() *WorkerPool {
		return NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "clamp-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("clamp-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    bigOutput,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK: true,
					})
					_ = send(done)
				}), nil
			},
		})
	}

	t.Run("max_output_tokens=2_000_000 clamps to MaxCellOutputTokens and retains artifact", func(t *testing.T) {
		t.Parallel()
		pool := makePool()
		defer pool.Close()
		lease, err := pool.Acquire(context.Background(), "sess-clamp-1")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		var retained int
		res := ExecuteCell(context.Background(), CellRequest{
			CellID:          "cell-clamp-1",
			CellGen:         1,
			Code:            "text(big)",
			MaxOutputTokens: 2_000_000,
			Lease:           lease,
			Host: &stubBridgeHost{
				retainArtifact: func(data []byte) (string, error) {
					retained = len(data)
					return "artifact:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil
				},
			},
		})
		if !res.OK {
			t.Fatalf("expected OK, got err=%q", res.ErrorMessage)
		}
		maxAllowed := MaxCellOutputTokens*4 + ManifestMaxChars + 256
		if len(res.Output) > maxAllowed {
			t.Fatalf("projected Output len = %d, want <= %d (clamped to MaxCellOutputTokens=%d)", len(res.Output), maxAllowed, MaxCellOutputTokens)
		}
		if res.RetainedArtifactRef == "" || retained != len(bigOutput) {
			t.Fatalf("expected overflow retention into artifactstore, got ref=%q retained=%d", res.RetainedArtifactRef, retained)
		}
	})

	t.Run("smaller MaxOutputChars cap overrides token projection", func(t *testing.T) {
		t.Parallel()
		pool := makePool()
		defer pool.Close()
		lease, err := pool.Acquire(context.Background(), "sess-clamp-2")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:          "cell-clamp-2",
			CellGen:         1,
			Code:            "text(big)",
			MaxOutputTokens: 4_000,
			MaxOutputChars:  1_200,
			Lease:           lease,
			Host:            &stubBridgeHost{},
		})
		if !res.OK {
			t.Fatalf("expected OK, got err=%q", res.ErrorMessage)
		}
		if len(res.Output) > 1_600 {
			t.Fatalf("projected Output len = %d, want bounded near MaxOutputChars=1200", len(res.Output))
		}
		if res.RetainedArtifactRef == "" {
			t.Fatal("expected overflow retention into artifactstore under MaxOutputChars")
		}
	})
}

func TestDecodeArtifactArgs_StrictJSON(t *testing.T) {
	t.Parallel()
	if _, err := decodeArtifactArgs([]byte(`{"op":"read","ref":"artifact:1","maxBytes":4096}`)); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	if _, err := decodeArtifactArgs([]byte(`{"op":"read","ref":"artifact:1","max_bytes":4096}`)); err == nil {
		t.Fatal("expected unknown snake_case field to fail")
	}
	if _, err := decodeArtifactArgs([]byte(`{"op":"stat","ref":"artifact:1"} {"op":"read","ref":"artifact:2"}`)); err == nil {
		t.Fatal("expected trailing concatenated JSON value to fail")
	}
}

func TestCodeModeBridge_ArtifactRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	var artifactHostCalled atomic.Bool
	var gotResp codemodewire.HostResponsePayload
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "artifact-unknown-fields",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("artifact-unknown-fields", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, err := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-art-bad", codemodewire.HostCallPayload{
					Method: "artifact",
					Args:   json.RawMessage(`{"op":"read","ref":"artifact:1","max_bytes":4096}`),
				})
				if err != nil {
					t.Errorf("NewFrame: %v", err)
					return
				}
				_ = send(hc)
				rf, err := fr.ReadFrame()
				if err == nil {
					_ = codemodewire.DecodePayload(rf, &gotResp)
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:     true,
					Result: json.RawMessage(`{"checked":true}`),
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-art-unknown")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-art-unknown",
		CellGen: 1,
		Code:    "return 1;",
		Lease:   lease,
		Host: &stubBridgeHost{
			artifactOp: func(ctx context.Context, req BridgeArtifactRequest) (any, error) {
				artifactHostCalled.Store(true)
				return map[string]any{"data": "should-not-run"}, nil
			},
		},
	})
	if !res.OK {
		t.Fatalf("expected outer cell OK, got err=%q", res.ErrorMessage)
	}
	if artifactHostCalled.Load() {
		t.Fatal("Host.ArtifactOp must not be called when artifact payload contains unknown snake_case fields")
	}
	if gotResp.OK || gotResp.Error == nil || gotResp.Error.Code != "validation" {
		t.Fatalf("host response = %+v, want OK=false Error.Code=validation", gotResp)
	}
}

func TestCodeModeBridge_SleepHostCallAndCancel(t *testing.T) {
	t.Run("sleep completes and rejects invalid bounds", func(t *testing.T) {
		var okResp, badResp codemodewire.HostResponsePayload
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "sleep-ok",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("sleep-ok", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-sleep-ok", codemodewire.HostCallPayload{
						Method: "sleep",
						Args:   json.RawMessage(`{"ms":10}`),
					})
					_ = send(hc1)
					if rf, err := fr.ReadFrame(); err == nil {
						_ = codemodewire.DecodePayload(rf, &okResp)
					}
					hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-sleep-bad", codemodewire.HostCallPayload{
						Method: "sleep",
						Args:   json.RawMessage(`{"ms":9999999}`),
					})
					_ = send(hc2)
					if rf, err := fr.ReadFrame(); err == nil {
						_ = codemodewire.DecodePayload(rf, &badResp)
					}
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:     true,
						Result: json.RawMessage(`{"slept":true}`),
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-sleep-ok")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:  "cell-sleep-ok",
			CellGen: 1,
			Code:    "await sleep(10);",
			Lease:   lease,
			Host:    &stubBridgeHost{},
		})
		if !res.OK {
			t.Fatalf("expected cell OK, got status=%q err=%q", res.Status, res.ErrorMessage)
		}
		if !okResp.OK {
			t.Fatalf("sleep(10) response = %+v, want OK=true", okResp)
		}
		if badResp.OK || badResp.Error == nil || badResp.Error.Code != "validation" {
			t.Fatalf("sleep(9999999) response = %+v, want validation error", badResp)
		}
	})

	t.Run("in-flight sleep cancels cleanly on cell timeout without leaking", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "sleep-cancel",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("sleep-cancel", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-sleep-long", codemodewire.HostCallPayload{
						Method: "sleep",
						Args:   json.RawMessage(`{"ms":60000}`),
					})
					_ = send(hc)
					_, _ = fr.ReadFrame()
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-sleep-cancel")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Discard()

		start := time.Now()
		res := ExecuteCell(context.Background(), CellRequest{
			CellID:    "cell-sleep-cancel",
			CellGen:   1,
			Code:      "await sleep(60000);",
			TimeoutMS: 50,
			Limits:    CellLimits{CancelDrainTimeout: 100 * time.Millisecond},
			Lease:     lease,
			Host:      &stubBridgeHost{},
		})
		if res.OK || res.Status != "timeout" {
			t.Fatalf("expected timeout, got ok=%v status=%q err=%q", res.OK, res.Status, res.ErrorMessage)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("cell with in-flight sleep took %v to cancel", time.Since(start))
		}
	})
}

func TestCodeModeBridge_DefaultTimeoutAndNestedShellExtension(t *testing.T) {
	if DefaultTimeoutMS < 300_000 {
		t.Fatalf("DefaultTimeoutMS = %d, want >= 300000 so default 120s shell auto-background completes inside cell", DefaultTimeoutMS)
	}

	t.Run("default cell timeout extends when nested tool requests longer timeout", func(t *testing.T) {
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "extend-default",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("extend-default", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-shell-ext", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"shell","args":{"command":"long"}}`),
					})
					_ = send(hc)
					_, _ = fr.ReadFrame()
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:     true,
						Result: json.RawMessage(`{"done":true}`),
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-extend-default")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:  "cell-extend-default",
			CellGen: 1,
			Code:    "await tools.shell({command:'long', timeout_ms: 500});",
			Limits: CellLimits{
				DefaultTimeoutMS: 60,
				MaxTimeoutMS:     2000,
			},
			Lease: lease,
			Host: &stubBridgeHost{
				execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
					if req.ExtendTimeout == nil {
						return BridgeToolResult{OK: false, ErrorCode: "missing_extend", ErrorMessage: "ExtendTimeout callback nil"}
					}
					req.ExtendTimeout(500 * time.Millisecond)
					select {
					case <-time.After(140 * time.Millisecond):
						return BridgeToolResult{OK: true, Value: map[string]any{"ok": true}}
					case <-ctx.Done():
						return BridgeToolResult{OK: false, ErrorCode: "canceled", ErrorMessage: ctx.Err().Error()}
					}
				},
			},
		})
		if !res.OK {
			t.Fatalf("expected cell to succeed after default timeout extension, got status=%q err=%q", res.Status, res.ErrorMessage)
		}
	})

	t.Run("explicit outer cell TimeoutMS is never extended", func(t *testing.T) {
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "no-extend-explicit",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("no-extend-explicit", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-shell-noext", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"shell","args":{"command":"long"}}`),
					})
					_ = send(hc)
					_, _ = fr.ReadFrame()
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-no-extend")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Discard()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:    "cell-no-extend",
			CellGen:   1,
			Code:      "await tools.shell({command:'long', timeout_ms: 500});",
			TimeoutMS: 60,
			Limits: CellLimits{
				DefaultTimeoutMS:   60,
				MaxTimeoutMS:       2000,
				CancelDrainTimeout: 100 * time.Millisecond,
			},
			Lease: lease,
			Host: &stubBridgeHost{
				execTool: func(ctx context.Context, req BridgeToolRequest) BridgeToolResult {
					if req.ExtendTimeout != nil {
						req.ExtendTimeout(500 * time.Millisecond)
					}
					select {
					case <-time.After(250 * time.Millisecond):
						return BridgeToolResult{OK: true, Value: map[string]any{"ok": true}}
					case <-ctx.Done():
						return BridgeToolResult{OK: false, ErrorCode: "canceled", ErrorMessage: ctx.Err().Error()}
					}
				},
			},
		})
		if res.OK || res.Status != "timeout" {
			t.Fatalf("expected explicit outer timeout to still fire, got ok=%v status=%q", res.OK, res.Status)
		}
	})

	t.Run("pauseableTimer ExtendToAtLeast updates remaining while paused and arms on resume", func(t *testing.T) {
		clk := agenttest.NewFakeClock()
		expired := make(chan struct{}, 1)
		tm := newPauseableTimer(clk, 100*time.Millisecond, func() {
			select {
			case expired <- struct{}{}:
			default:
			}
		})
		tm.Start()
		clk.Advance(40 * time.Millisecond)
		tm.Pause(true)

		extended, newRem := tm.ExtendToAtLeast(300*time.Millisecond, 500*time.Millisecond)
		if !extended || newRem != 300*time.Millisecond {
			t.Fatalf("ExtendToAtLeast while paused = (%v, %v), want (true, 300ms)", extended, newRem)
		}
		tm.Pause(false)
		clk.Advance(200 * time.Millisecond)
		select {
		case <-expired:
			t.Fatal("timer expired before extended remaining elapsed after resume")
		case <-time.After(20 * time.Millisecond):
		}
		clk.Advance(100 * time.Millisecond)
		select {
		case <-expired:
		case <-time.After(time.Second):
			t.Fatal("timer did not expire once extended remaining elapsed after resume")
		}
	})
}

func TestCodeModeBridge_AgentSpawnDoesNotPauseCellTimeoutAfterReturningToJS(t *testing.T) {
	t.Parallel()
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "spawn-timeout",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("spawn-timeout", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-spawn", codemodewire.HostCallPayload{
					Method: "agent_spawn",
					Args:   json.RawMessage(`{"prompt":"background helper"}`),
				})
				_ = send(hc)
				// Read agent_spawn reply, then simulate JS looping locally without calling wait/stop.
				_, _ = fr.ReadFrame()
				// Wait for cancel_cell from host timeout.
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return
					}
					if f.Type == codemodewire.FrameCancelCell {
						done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
							OK:        false,
							ErrorCode: codemodewire.ErrCodeInterrupted,
							Error:     "interrupted",
						})
						_ = send(done)
						return
					}
				}
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-spawn-timeout")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	host := &stubBridgeHost{
		agentSpawn: func(context.Context, BridgeAgentRunRequest) (BridgeAgentSpawnResult, error) {
			return BridgeAgentSpawnResult{ID: "dlg_spawned_1"}, nil
		},
	}

	doneCh := make(chan CellResult, 1)
	go func() {
		doneCh <- ExecuteCell(context.Background(), CellRequest{
			CellID:    "cell-spawn-timeout",
			CellGen:   1,
			Code:      "await agents.spawn({prompt:'bg'}); while(true){}",
			TimeoutMS: 80,
			Limits:    CellLimits{CancelDrainTimeout: 200 * time.Millisecond},
			Lease:     lease,
			Host:      host,
		})
	}()
	select {
	case res := <-doneCh:
		if res.OK || res.Status != "timeout" {
			t.Fatalf("cell after agents.spawn = ok:%v status:%q err:%q, want timeout", res.OK, res.Status, res.ErrorMessage)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cell hung past 80ms timeout because agents.spawn left the cell timer paused")
	}
}

func TestCodeModeBridge_OversizedHostResponseReturnsCatchableErrorAndKeepsWorkerAlive(t *testing.T) {
	t.Parallel()

	var respCount atomic.Int32
	pool := NewWorkerPool(PoolConfig{
		BuildID: "oversized-reply",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("oversized-reply", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-big", codemodewire.HostCallPayload{
					Method: "tool",
					Args:   json.RawMessage(`{"name":"big_tool","args":{}}`),
				})
				_ = send(hc)
				resp, err := fr.ReadFrame()
				if err != nil {
					return
				}
				respCount.Add(1)
				var hr codemodewire.HostResponsePayload
				_ = codemodewire.DecodePayload(resp, &hr)
				result, _ := json.Marshal(map[string]any{
					"ok": hr.OK,
					"code": func() string {
						if hr.Error != nil {
							return hr.Error.Code
						}
						return ""
					}(),
				})
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:     true,
					Result: result,
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-oversized-reply")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	host := &stubBridgeHost{
		execTool: func(context.Context, BridgeToolRequest) BridgeToolResult {
			return BridgeToolResult{
				OK:    true,
				Value: map[string]any{"blob": strings.Repeat("A", codemodewire.MaxFrameBytes+64*1024)},
			}
		},
	}

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:    "cell-oversized-reply",
		CellGen:   1,
		Code:      "try { await tools.big_tool({}); } catch (e) { return e.code; }",
		TimeoutMS: 5000,
		Lease:     lease,
		Host:      host,
	})
	if !res.OK {
		t.Fatalf("cell aborted instead of delivering catchable error: status=%q code=%q err=%q", res.Status, res.ErrorCode, res.ErrorMessage)
	}
	if respCount.Load() != 1 {
		t.Fatalf("worker received %d host responses, want 1", respCount.Load())
	}
	if !strings.Contains(res.Output, `"response_too_large"`) {
		t.Fatalf("cell output = %q, want catchable response_too_large error", res.Output)
	}
}

func TestCodeModeBridge_ChunkedCellOutputConcatenatesChunksVerbatim(t *testing.T) {
	t.Parallel()

	wantReport := `{"report":"` + strings.Repeat("Z", 300*1024) + `"}`
	part1 := wantReport[:160*1024]
	part2 := wantReport[160*1024:]

	pool := NewWorkerPool(PoolConfig{
		BuildID: "chunked-json",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("chunked-json", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				// Distinct emission 1: console.log line.
				f0, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
					Channel: "stdout",
					Data:    "log-header",
				})
				_ = send(f0)
				// Distinct emission 2: single large JSON return split across 2 chunks.
				f1, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
					Channel:      "result",
					Data:         part1,
					Continuation: false,
				})
				_ = send(f1)
				f2, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
					Channel:      "result",
					Data:         part2,
					Continuation: true,
				})
				_ = send(f2)
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK: true,
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-chunked-json")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:    "cell-chunked-json",
		CellGen:   1,
		Code:      "console.log('log-header'); return { report: 'Z'.repeat(300*1024) };",
		TimeoutMS: 5000,
		Lease:     lease,
		Host:      &stubBridgeHost{},
	})
	if !res.OK {
		t.Fatalf("ExecuteCell failed: %+v", res)
	}
	wantFull := "log-header\n" + wantReport
	if res.FullOutput != wantFull {
		t.Fatalf("FullOutput len=%d (newlines=%d), want exact len=%d (newlines=1) with valid JSON intact",
			len(res.FullOutput), strings.Count(res.FullOutput, "\n"), len(wantFull))
	}
	jsonPart := strings.TrimPrefix(res.FullOutput, "log-header\n")
	if !json.Valid([]byte(jsonPart)) {
		t.Fatal("chunked JSON return was corrupted into invalid JSON")
	}
}
