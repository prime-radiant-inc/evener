package codemode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.uber.org/goleak"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

type stubBridgeHost struct {
	execTool       func(ctx context.Context, req BridgeToolRequest) BridgeToolResult
	artifactOp     func(ctx context.Context, req BridgeArtifactRequest) (any, error)
	llmQuery       func(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult
	agentRun       func(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error)
	agentSpawn     func(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentSpawnResult, error)
	agentSend      func(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error)
	agentWait      func(ctx context.Context, id string) (BridgeAgentResult, error)
	agentStop      func(ctx context.Context, id string) (any, error)
	onPhase        func(phase string, timestampMS int64)
	onLog          func(message, phase string)
	retainArtifact func(data []byte) (string, error)
	fsOp           func(ctx context.Context, req BridgeFSRequest) (any, error)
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
	return map[string]any{"ref": req.Ref}, nil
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

func (h *stubBridgeHost) AgentSend(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
	if h.agentSend != nil {
		return h.agentSend(ctx, req)
	}
	return BridgeAgentResult{}, ErrAgentsUnavailable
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

func (h *stubBridgeHost) FSOp(ctx context.Context, req BridgeFSRequest) (any, error) {
	if h.fsOp != nil {
		return h.fsOp(ctx, req)
	}
	return nil, &FSHostError{Code: "EOPNOTSUPP", Message: "stub host has no filesystem"}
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
		Wait: func() (int, error) {
			<-exited
			return 0, nil
		},
		Kill: kill,
	}
}

func TestCodeModeBridge_IngressCapsAndArtifactOverflow(t *testing.T) {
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

	t.Run("streamed report under 8 MiB plus inline summary exceeding 8 MiB emits ingress-cap notice", func(t *testing.T) {
		t.Parallel()
		const capBytes = 1024 // use Limits.MaxUncompressedOutputBytes for fast deterministic test
		streamedReport := strings.Repeat("R", capBytes-32)
		inlineSummary := `{"summary":"` + strings.Repeat("S", 128) + `"}`

		pool2 := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "cap-trailer-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("cap-trailer-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    streamedReport,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:     true,
						Result: json.RawMessage(inlineSummary),
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool2.Close()

		var retainedBytes []byte
		lease2, err := pool2.Acquire(context.Background(), "sess-cap-trailer")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease2.Release()

		res2 := ExecuteCell(context.Background(), CellRequest{
			CellID:          "cell-cap-trailer",
			CellGen:         1,
			Code:            "text(report); return summary;",
			MaxOutputTokens: 64,
			Limits:          CellLimits{MaxUncompressedOutputBytes: capBytes},
			Lease:           lease2,
			Host: &stubBridgeHost{
				retainArtifact: func(data []byte) (string, error) {
					retainedBytes = append([]byte(nil), data...)
					return "artifact:11111111111111111111111111111111", nil
				},
			},
		})
		if !res2.OK {
			t.Fatalf("expected OK, got err=%q", res2.ErrorMessage)
		}
		if !res2.OutputCappedAtIngress {
			t.Fatal("expected OutputCappedAtIngress=true when streamed report + inline summary exceeded ingress cap")
		}
		if len(res2.FullOutput) > capBytes {
			t.Fatalf("FullOutput len = %d > capBytes %d", len(res2.FullOutput), capBytes)
		}
		if !strings.Contains(res2.FullOutput, "ingress limit") {
			t.Fatalf("FullOutput missing ingress-cap marker:\n%s", res2.FullOutput)
		}
		if !strings.Contains(res2.FullOutput, inlineSummary) {
			t.Fatalf("FullOutput lost inline summary:\n%s", res2.FullOutput)
		}
		if !strings.Contains(string(retainedBytes), "ingress limit") {
			t.Fatalf("retained artifact silently omitted ingress-cap marker:\n%s", string(retainedBytes))
		}
	})
}

func TestCodeModeBridge_BlobCheckpointAndRestoreStream(t *testing.T) {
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
	snap, hashes, err := ws.loadGenerationWithBlobs(res.WorkspaceGenID)
	if err != nil {
		t.Fatalf("loadGenerationWithBlobs: %v", err)
	}
	if len(hashes) != 1 || validateBlobHash(hashes[0]) != nil {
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
}

func TestCodeModeBridge_PhaseAndLogTelemetry(t *testing.T) {
	t.Parallel()

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "phase-log-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("phase-log-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				p1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-phase", codemodewire.HostCallPayload{
					Method: "phase",
					Args:   json.RawMessage(`{"phase":"parse"}`),
				})
				_ = send(p1)
				_, _ = fr.ReadFrame()

				l1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-log", codemodewire.HostCallPayload{
					Method: "log",
					Args:   json.RawMessage(`{"message":"loaded 3 rows","phase":"parse"}`),
				})
				_ = send(l1)
				_, _ = fr.ReadFrame()

				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:     true,
					Result: json.RawMessage(`3`),
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	var gotPhases []string
	var gotLogs []string
	host := &stubBridgeHost{
		onPhase: func(phase string, _ int64) { gotPhases = append(gotPhases, phase) },
		onLog:   func(msg, phase string) { gotLogs = append(gotLogs, phase+":"+msg) },
	}

	lease, err := pool.Acquire(context.Background(), "sess-phase")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:      "cell-phase",
		OuterCallID: "outer-phase",
		CellGen:     1,
		Code:        "await phase('parse'); await log('loaded 3 rows'); return 3;",
		Lease:       lease,
		Host:        host,
	})
	if !res.OK {
		t.Fatalf("expected OK, got err=%q", res.ErrorMessage)
	}
	if len(gotPhases) != 1 || gotPhases[0] != "parse" {
		t.Fatalf("OnPhase calls = %v, want [parse]", gotPhases)
	}
	if len(gotLogs) != 1 || gotLogs[0] != "parse:loaded 3 rows" {
		t.Fatalf("OnLog calls = %v, want [parse:loaded 3 rows]", gotLogs)
	}
	if len(res.Evidence.Phases) != 1 || res.Evidence.Phases[0].Phase != "parse" {
		t.Fatalf("Evidence.Phases = %+v, want [parse]", res.Evidence.Phases)
	}
}

func TestCodeModeBridge_FloodingWorkerTimeoutDoesNotDeadlockSettlementFence(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "flood-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("flood-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				for i := range 128 {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "log",
						Data:    "flood-line",
					})
					if err := send(out); err != nil {
						return
					}
					if i == 127 {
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
			OutputLimit:     schema.ToolOutputLimit{MaxChars: 1_200, Strategy: schema.TruncHeadTail},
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

	t.Run("small max_output_tokens=32 honors 128-byte budget including manifest and keeps artifact ref", func(t *testing.T) {
		t.Parallel()
		mediumOut := strings.Repeat("M", 200)
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "small-budget-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("small-budget-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    mediumOut,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
						OK:       true,
						Manifest: []codemodewire.ManifestEntry{{Name: "rows", Type: "array", Preview: "[1,2,3,4,5]"}},
					})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-small-budget")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:          "cell-small-budget",
			CellGen:         1,
			Code:            "text('M'.repeat(200))",
			MaxOutputTokens: 32, // 128-byte budget
			Lease:           lease,
			Host:            &stubBridgeHost{},
		})
		if !res.OK {
			t.Fatalf("expected OK, got err=%q", res.ErrorMessage)
		}
		if len(res.Output) > 128 {
			t.Fatalf("projected Output len = %d, want <= 128 (max_output_tokens=32): %q", len(res.Output), res.Output)
		}
		if !strings.Contains(res.Output, "artifact:") {
			t.Fatalf("expected artifact reference in projected Output, got: %q", res.Output)
		}
	})

	t.Run("tight max_output_tokens=32 with TruncTail preserves suffix without leading text", func(t *testing.T) {
		t.Parallel()
		report := "HEAD_SENTINEL_" + strings.Repeat("x", 300) + "_TAIL_SENTINEL"
		retainFn := func([]byte) (string, error) { return "artifact:0123456789abcdef0123456789abcdef", nil }
		// 128-byte budget (max_output_tokens=32): fallback preview must spend
		// all available preview bytes on the suffix when Strategy is TruncTail.
		out, ref, _, _ := projectCellOutput(report, 128, schema.ToolOutputLimit{
			MaxChars: 16_000,
			Strategy: schema.TruncTail,
		}, "", retainFn)
		if len(out) > 128 {
			t.Fatalf("TruncTail 128-byte output len = %d > 128: %q", len(out), out)
		}
		if ref == "" || !strings.Contains(out, ref) {
			t.Fatalf("expected retained artifact ref %q in output: %q", ref, out)
		}
		if strings.Contains(out, "HEAD_SENTINEL") || !strings.Contains(out, "TAIL_SENTINEL") {
			t.Fatalf("TruncTail under tight 128-byte budget should keep TAIL_SENTINEL and drop HEAD_SENTINEL: %q", out)
		}
	})

	t.Run("tight default TruncHeadTail keeps both head and tail when preview space remains", func(t *testing.T) {
		t.Parallel()
		report := "HEAD_SENTINEL_" + strings.Repeat("x", 300) + "_TAIL_SENTINEL"
		retainFn := func([]byte) (string, error) { return "artifact:0123456789abcdef0123456789abcdef", nil }
		// 96-byte budget: detailed marker+retention note exceeds budget, so the
		// compact notice path runs and must still keep both head and tail.
		out, ref, _, _ := projectCellOutput(report, 96, schema.ToolOutputLimit{
			MaxChars: 16_000,
			Strategy: schema.TruncHeadTail,
		}, "", retainFn)
		if len(out) > 96 {
			t.Fatalf("TruncHeadTail 96-byte output len = %d > 96: %q", len(out), out)
		}
		if ref == "" || !strings.Contains(out, ref) {
			t.Fatalf("expected retained artifact ref %q in output: %q", ref, out)
		}
		if !strings.Contains(out, "HEAD_SENTINEL") || !strings.Contains(out, "TAIL_SENTINEL") {
			t.Fatalf("TruncHeadTail under tight 96-byte budget dropped head or tail: %q", out)
		}
	})

	t.Run("line-limited trailing-newline output with workspace manifest never exceeds maxChars", func(t *testing.T) {
		t.Parallel()
		raw := "line-1\nline-2\nline-3\nline-4\nline-5\n" // ends in \n (sepLen == 0 when unedited)
		manifest := "[workspace] x:number=1"
		// Exact budget where len(raw)+len(manifest) == maxChars, so a rebuilt
		// preview ending without \n needs a separator byte before manifest.
		maxChars := len(raw) + len(manifest)
		retainFn := func([]byte) (string, error) { return "artifact:0123456789abcdef0123456789abcdef", nil }
		for _, strategy := range []schema.TruncationStrategy{"", schema.TruncHeadTail, schema.TruncHead, schema.TruncTail, schema.TruncHeadCount} {
			out, ref, _, _ := projectCellOutput(raw, maxChars, schema.ToolOutputLimit{
				MaxChars: maxChars,
				MaxLines: 2,
				Strategy: strategy,
			}, manifest, retainFn)
			if len(out) > maxChars {
				t.Fatalf("strategy=%q produced len=%d > maxChars=%d: %q", strategy, len(out), maxChars, out)
			}
			if ref != "artifact:0123456789abcdef0123456789abcdef" {
				t.Fatalf("strategy=%q lost artifactRef on completion event: got %q", strategy, ref)
			}
		}
		// Tiny maxChars cannot fit inline artifact ref but still returns it for the completion event.
		tinyOut, tinyRef, _, _ := projectCellOutput(raw, 16, schema.ToolOutputLimit{
			MaxChars: 16,
			Strategy: schema.TruncHeadTail,
		}, manifest, retainFn)
		if len(tinyOut) > 16 {
			t.Fatalf("tiny maxChars=16 output len=%d > 16: %q", len(tinyOut), tinyOut)
		}
		if tinyRef != "artifact:0123456789abcdef0123456789abcdef" {
			t.Fatalf("tiny maxChars=16 lost artifactRef: got %q", tinyRef)
		}
	})

	t.Run("line-limited short output under tight max_output_tokens=40 does not panic and stays within budget", func(t *testing.T) {
		t.Parallel()
		elevenLines := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk" // 21 bytes, 11 lines
		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "line-tight-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("line-tight-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
						Channel: "text",
						Data:    elevenLines,
					})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
				}), nil
			},
		})
		defer pool.Close()

		lease, err := pool.Acquire(context.Background(), "sess-line-tight")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer lease.Release()

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:          "cell-line-tight",
			CellGen:         1,
			Code:            "text('a\\nb\\nc\\nd\\ne\\nf\\ng\\nh\\ni\\nj\\nk')",
			MaxOutputTokens: 40, // 160-byte budget
			OutputLimit:     schema.ToolOutputLimit{MaxChars: 16_000, MaxLines: 10, Strategy: schema.TruncHeadTail},
			Lease:           lease,
			Host:            &stubBridgeHost{},
		})
		if !res.OK {
			t.Fatalf("expected OK, got err=%q", res.ErrorMessage)
		}
		if len(res.Output) > 160 {
			t.Fatalf("projected Output len = %d > 160: %q", len(res.Output), res.Output)
		}
		if !strings.Contains(res.Output, "artifact:") {
			t.Fatalf("expected artifact reference in projected Output, got: %q", res.Output)
		}
		if strings.Contains(res.Output, "\nf\n") {
			t.Fatalf("expected middle line 'f' omitted by 10-line limit, got: %q", res.Output)
		}

		// Exhaustive matrix over tight budgets, strategies, and line limits to
		// guarantee projectCellOutput never panics and always stays <= maxChars.
		strategies := []schema.TruncationStrategy{"", schema.TruncHeadTail, schema.TruncHead, schema.TruncTail, schema.TruncHeadCount}
		inputs := []string{"x", elevenLines, strings.Repeat("é", 40), strings.Repeat("line\n", 30)}
		retainFn := func([]byte) (string, error) { return "artifact:0123456789abcdef0123456789abcdef", nil }
		for _, strategy := range strategies {
			for _, maxLines := range []int{0, 1, 5, 10} {
				for _, maxChars := range []int{4, 32, 64, 128, 160, 256, 512} {
					for _, in := range inputs {
						out, _, _, _ := projectCellOutput(in, maxChars, schema.ToolOutputLimit{
							MaxChars: maxChars,
							MaxLines: maxLines,
							Strategy: strategy,
						}, "[workspace] a:number=1", retainFn)
						if len(out) > maxChars {
							t.Fatalf("projectCellOutput(len=%d, maxChars=%d, maxLines=%d, strategy=%q) produced len %d > %d: %q",
								len(in), maxChars, maxLines, strategy, len(out), maxChars, out)
						}
					}
				}
			}
		}
	})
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

func TestCodeModeBridge_OversizedHostResponseReturnsCatchableErrorAndKeepsWorkerAlive(t *testing.T) {
	t.Parallel()

	// Raw 0x80 bytes copy verbatim (1 byte each) through json.RawMessage on the
	// inbound phase host_call frame, then decode to U+FFFD (3 UTF-8 bytes each)
	// on json.Unmarshal — pushing the outbound HostResponsePayload over MaxFrameBytes.
	bigPhase := strings.Repeat("\x80", codemodewire.MaxFrameBytes/2)
	cases := []struct {
		name     string
		method   string
		rawArgs  json.RawMessage
		wantCode string
		host     *stubBridgeHost
	}{
		{
			name:     "phase_returns_response_too_large",
			method:   "phase",
			rawArgs:  json.RawMessage(`{"phase":"` + bigPhase + `"}`),
			wantCode: "response_too_large",
			host:     &stubBridgeHost{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var respCount atomic.Int32
			pool := NewWorkerPool(PoolConfig{
				BuildID: "oversized-reply-" + tc.name,
				SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
					return spawnScriptedWorker("oversized-reply-"+tc.name, func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
						hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-big", codemodewire.HostCallPayload{
							Method: tc.method,
							Args:   tc.rawArgs,
						})
						if err := send(hc); err != nil {
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
								OK:    false,
								Error: "send host_call failed: " + err.Error(),
							})
							_ = send(done)
							return
						}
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

			lease, err := pool.Acquire(context.Background(), "sess-"+tc.name)
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}
			defer lease.Release()

			res := ExecuteCell(context.Background(), CellRequest{
				CellID:    "cell-" + tc.name,
				CellGen:   1,
				Code:      "oversized host reply test",
				TimeoutMS: 30000,
				Lease:     lease,
				Host:      tc.host,
			})
			if !res.OK {
				t.Fatalf("cell aborted instead of delivering catchable error: status=%q code=%q err=%q", res.Status, res.ErrorCode, res.ErrorMessage)
			}
			if respCount.Load() != 1 {
				t.Fatalf("worker received %d host responses, want 1", respCount.Load())
			}
			if !strings.Contains(res.Output, `"`+tc.wantCode+`"`) {
				t.Fatalf("cell output = %q, want catchable %s error", res.Output, tc.wantCode)
			}
		})
	}
}

func TestCodeModeBridge_MethodFSCwdAndErrnoPropagation(t *testing.T) {
	t.Parallel()

	var okResp, errResp codemodewire.HostResponsePayload
	pool := NewWorkerPool(PoolConfig{
		BuildID: "fs-cwd-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("fs-cwd-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-cwd", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   json.RawMessage(`{"op":"cwd"}`),
				})
				_ = send(hc1)
				if rf, err := fr.ReadFrame(); err == nil {
					_ = codemodewire.DecodePayload(rf, &okResp)
				}
				hc2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-bad", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   json.RawMessage(`{"op":"unknown"}`),
				})
				_ = send(hc2)
				if rf, err := fr.ReadFrame(); err == nil {
					_ = codemodewire.DecodePayload(rf, &errResp)
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-fs-cwd")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-fs-cwd",
		CellGen: 1,
		Code:    "process.cwd();",
		Lease:   lease,
		Host: &stubBridgeHost{
			fsOp: func(ctx context.Context, req BridgeFSRequest) (any, error) {
				if req.Payload.Op == "cwd" {
					return map[string]any{"path": "/work/tree", "platform": "linux"}, nil
				}
				return nil, &FSHostError{Code: "EINVAL", Message: "EINVAL: unknown fs operation " + req.Payload.Op}
			},
		},
	})
	if !res.OK {
		t.Fatalf("expected cell OK, got status=%q err=%q", res.Status, res.ErrorMessage)
	}
	if !okResp.OK || !strings.Contains(string(okResp.Result), `"/work/tree"`) {
		t.Fatalf("cwd response = %+v, want OK with /work/tree", okResp)
	}
	if errResp.OK || errResp.Error == nil || errResp.Error.Code != "EINVAL" {
		t.Fatalf("unknown op response = %+v, want EINVAL FSHostError", errResp)
	}
}

// TestCodeModeBridge_XMLHeavyFSReplyRidesUnescaped pins that an fs reply
// carrying markup-heavy text is sized and encoded without Go's default JSON
// HTML escaping: '<'/'>"/'&' are legal inside JSON strings, and escaping each
// to a six-byte \u00XX form multiplies markup files past the frame cap that
// the raw bytes fit comfortably.
func TestCodeModeBridge_XMLHeavyFSReplyRidesUnescaped(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1,
		MaxLiveWorkers: 1,
		BuildID:        "bridge-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("bridge-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_xml", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   json.RawMessage(`{"op":"readFile","path":"index.xml","encoding":"utf8"}`),
				})
				_ = send(hc)
				ok := false
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						break
					}
					if f.Type != codemodewire.FrameHostResponse || f.ReqID != "hc_xml" {
						continue
					}
					var rep codemodewire.HostResponsePayload
					if codemodewire.DecodePayload(f, &rep) == nil && rep.OK {
						ok = !bytes.Contains(rep.Result, []byte(`\u003c`)) && len(rep.Result) < 3_000_000
					}
					break
				}
				done := codemodewire.CellDonePayload{Manifest: []codemodewire.ManifestEntry{}}
				if ok {
					done.OK = true
				} else {
					done.Error = "xml reply was escaped or oversized"
				}
				doneFrame, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, done)
				_ = send(doneFrame)
			}), nil
		},
	})
	defer pool.Close()

	// 700 KiB of markup: raw it fits the frame cap easily; with each '<'
	// HTML-escaped to a six-byte form it would blow past it.
	host := &stubBridgeHost{
		fsOp: func(ctx context.Context, req BridgeFSRequest) (any, error) {
			return map[string]any{"data": strings.Repeat("<tag>&", 100_000)}, nil
		},
	}

	lease, err := pool.Acquire(context.Background(), "sess-fs-xml")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-fs-xml",
		CellGen: 1,
		Code:    "fs.readFileSync('index.xml', 'utf8')",
		Lease:   lease,
		Host:    host,
	})
	if !res.OK {
		t.Fatalf("cell result = ok:%v status:%q code:%q err:%q, want the markup-heavy read delivered unescaped", res.OK, res.Status, res.ErrorCode, res.ErrorMessage)
	}
}

// TestCodeModeBridge_SequentialFSCallsBeyondOutstandingLimitAllSucceed pins
// the in-flight slot budget: sequential fs host calls (the __hostCallSync__
// path behind fs.readFileSync) must not accumulate against
// max_outstanding_host_calls, because every reply drains through the reply
// channel like every other host method.
func TestCodeModeBridge_SequentialFSCallsBeyondOutstandingLimitAllSucceed(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	const fsCalls = codemodewire.MaxOutstandingHostCalls + 8
	var hostCalls atomic.Int64

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1,
		MaxLiveWorkers: 1,
		BuildID:        "bridge-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("bridge-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				for i := range fsCalls {
					reqID := fmt.Sprintf("hc_fs_%d", i)
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, reqID, codemodewire.HostCallPayload{
						Method: codemodewire.MethodFS,
						Args:   json.RawMessage(fmt.Sprintf(`{"op":"readFile","path":"note_%d.md"}`, i)),
					})
					_ = send(hc)
					// __hostCallSync__ semantics: block until this call's reply lands.
					for {
						respFrame, err := fr.ReadFrame()
						if err != nil {
							return
						}
						if respFrame.Type != codemodewire.FrameHostResponse || respFrame.ReqID != reqID {
							continue
						}
						var resp codemodewire.HostResponsePayload
						if err := codemodewire.DecodePayload(respFrame, &resp); err != nil || !resp.OK {
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
								OK:        false,
								ErrorCode: codemodewire.ErrCodeRuntime,
								Error:     fmt.Sprintf("fs call %d rejected: decode_err=%v ok=%v error=%+v", i, err, resp.OK, resp.Error),
							})
							_ = send(done)
							return
						}
						break
					}
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:       true,
					Manifest: []codemodewire.ManifestEntry{},
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	host := &stubBridgeHost{
		fsOp: func(ctx context.Context, req BridgeFSRequest) (any, error) {
			hostCalls.Add(1)
			return map[string]any{"data": "note body"}, nil
		},
	}

	lease, err := pool.Acquire(context.Background(), "sess-fs-sync")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-1",
		CellGen: 1,
		Code:    "fs.readFileSync loop over 40 notes via __hostCallSync__",
		Lease:   lease,
		Host:    host,
	})

	if !res.OK {
		t.Fatalf("expected cell to succeed with %d sequential fs calls, got status=%s code=%s msg=%s", fsCalls, res.Status, res.ErrorCode, res.ErrorMessage)
	}
	if got := hostCalls.Load(); got != fsCalls {
		t.Fatalf("host fs calls = %d, want %d (later calls were rejected before reaching the host)", got, fsCalls)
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
				f0, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
					Channel: "stdout",
					Data:    "log-header",
				})
				_ = send(f0)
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

func TestCodeModeBridge_TimeoutAndCancelAlwaysDiscardWorkerEvenOnCleanAck(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		cancelCtx bool
		wantStat  string
	}{
		{name: "timeout_clean_ack", cancelCtx: false, wantStat: "timeout"},
		{name: "outer_cancel_clean_ack", cancelCtx: true, wantStat: "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool := NewWorkerPool(PoolConfig{
				MaxActiveCPU:   2,
				MaxLiveWorkers: 2,
				BuildID:        "discard-ack-test",
				SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
					return spawnScriptedWorker("discard-ack-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
						hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-sleep", codemodewire.HostCallPayload{
							Method: "sleep",
							Args:   json.RawMessage(`{"ms":60000}`),
						})
						_ = send(hc)
						// Wait for cancel_cell and respond cleanly with cell_done.
						for {
							f, err := fr.ReadFrame()
							if err != nil {
								return
							}
							if f.Type == codemodewire.FrameCancelCell {
								done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
									OK:        false,
									ErrorCode: "canceled",
									Error:     "cell canceled",
								})
								_ = send(done)
								return
							}
						}
					}), nil
				},
			})
			defer pool.Close()

			lease, err := pool.Acquire(context.Background(), "sess-"+tc.name)
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}
			defer lease.Release()

			ctx := context.Background()
			timeoutMS := 40
			if tc.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				timeoutMS = 5000
				time.AfterFunc(40*time.Millisecond, cancel)
			}

			res := ExecuteCell(ctx, CellRequest{
				CellID:    "cell-" + tc.name,
				CellGen:   1,
				Code:      "existingKey = 'mutated'; await sleep(60000);",
				TimeoutMS: timeoutMS,
				Lease:     lease,
				Host:      &stubBridgeHost{},
			})
			if res.OK || res.Status != tc.wantStat {
				t.Fatalf("status = (%v, %q), want (false, %q)", res.OK, res.Status, tc.wantStat)
			}
			if !res.DiscardWorker {
				t.Fatalf("DiscardWorker = false after %s with clean cancel_cell ack, want true so mutated worker state is never reused", tc.name)
			}
		})
	}
}

func TestCodeModeBridge_KeepsCPUPermitDuringInFlightSleep(t *testing.T) {
	t.Parallel()

	sleepStarted := make(chan struct{})
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1,
		MaxLiveWorkers: 2,
		BuildID:        "permit-hold-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("permit-hold-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-sleep", codemodewire.HostCallPayload{
					Method: "sleep",
					Args:   json.RawMessage(`{"ms":120}`),
				})
				_ = send(hc)
				select {
				case <-sleepStarted:
				default:
					close(sleepStarted)
				}
				_, _ = fr.ReadFrame()
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK: true,
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease1, err := pool.Acquire(context.Background(), "sess-hold-1")
	if err != nil {
		t.Fatalf("Acquire(lease1): %v", err)
	}
	defer lease1.Release()

	doneCh := make(chan CellResult, 1)
	go func() {
		doneCh <- ExecuteCell(context.Background(), CellRequest{
			CellID:  "cell-hold",
			CellGen: 1,
			Code:    "sleep(120); /* keep computing */",
			Lease:   lease1,
			Host:    &stubBridgeHost{},
		})
	}()

	<-sleepStarted
	// Give ExecuteCell time to return to its idle select loop.
	time.Sleep(25 * time.Millisecond)

	// Because the worker can continue computing after scheduling sleep, the
	// bridge must keep its CPU permit so a second session cannot exceed MaxActiveCPU=1.
	contendCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if l2, l2Err := pool.Acquire(contendCtx, "sess-hold-2"); l2Err == nil {
		l2.Release()
		t.Fatal("second session acquired CPU permit while cell 1 was still active during in-flight sleep")
	}

	res := <-doneCh
	if !res.OK {
		t.Fatalf("cell 1 failed: %q", res.ErrorMessage)
	}
}

func TestCodeModeBridge_BoundsPhaseEvidenceAsItArrives(t *testing.T) {
	t.Parallel()

	const totalPhases = 500
	bigSuffix := strings.Repeat("p", 1024)
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "phase-bound-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("phase-bound-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				for i := range totalPhases {
					args, _ := json.Marshal(map[string]string{"phase": strings.Repeat("x", 4) + "_" + string(rune('a'+(i%26))) + "_" + bigSuffix})
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-p", codemodewire.HostCallPayload{
						Method: "phase",
						Args:   args,
					})
					_ = send(hc)
					_, _ = fr.ReadFrame()
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK: true,
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-phase-bound")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-phase-bound",
		CellGen: 1,
		Code:    "for (let i = 0; i < 500; i++) await phase(label);",
		Lease:   lease,
		Host:    &stubBridgeHost{},
	})
	if !res.OK {
		t.Fatalf("ExecuteCell failed: %q", res.ErrorMessage)
	}
	if len(res.Evidence.Phases) > 256 {
		t.Fatalf("retained Phases len = %d, want <= 256", len(res.Evidence.Phases))
	}
	if res.Evidence.OmittedCalls != totalPhases-len(res.Evidence.Phases) {
		t.Fatalf("OmittedCalls = %d, want %d", res.Evidence.OmittedCalls, totalPhases-len(res.Evidence.Phases))
	}
	for i, p := range res.Evidence.Phases {
		if len(p.Phase) > 256 {
			t.Fatalf("Phase[%d] len = %d, want <= 256", i, len(p.Phase))
		}
	}

	// Verify shortened phase labels detach from oversized backing allocations.
	bigLabel := strings.Repeat("Z", 64<<10)
	shortened := clampPhaseLabel(bigLabel)
	if len(shortened) != maxPhaseLabelBytes {
		t.Fatalf("clampPhaseLabel len = %d, want %d", len(shortened), maxPhaseLabelBytes)
	}
	if unsafe.StringData(shortened) == unsafe.StringData(bigLabel) {
		t.Fatal("clampPhaseLabel aliased backing memory of oversized label; expected strings.Clone")
	}
}

func TestRewriteSnapshotBlobIDs_PreservesUnpairedUTF16Surrogates(t *testing.T) {
	t.Parallel()

	const hash1 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const hash2 = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	// Snapshot covers real internal/codeworker/clone.go tagged structures:
	// spilled string + spilled ArrayBuffer inside u8v + obj/map/arr/set/sarr
	// alongside inline lone UTF-16 surrogate halves in values and tuple keys.
	snap := []byte(`{"schema_version":1,"bindings":[` +
		`["src",{"$t":"blob","blob_id":"blob_1_1","kind":"string","bytes":300000}],` +
		`["hi","\ud83d"],["lo","\ude00"],` +
		`["obj",{"$t":"obj","id":1,"e":[["\ud83d","\ude00"],["nested",{"$t":"arr","id":2,"v":[{"$t":"u8v","id":3,"buf":{"$t":"blob","id":4,"kind":"uint8array","blob_id":"blob_1_2","bytes":300000},"o":0,"l":300000}]}]]}],` +
		`["mp",{"$t":"map","id":5,"e":[[{"$t":"blob","blob_id":"blob_1_1","kind":"string","bytes":300000},{"$t":"set","id":6,"v":[{"$t":"sarr","id":7,"l":3,"e":[[0,{"$t":"blob","blob_id":"blob_1_2","kind":"uint8array","bytes":300000}]]}]}]]}]` +
		`],"blobs":[{"id":"blob_1_1","kind":"string","bytes":300000},{"id":"blob_1_2","kind":"uint8array","bytes":300000}]}`)

	rewritten, err := rewriteSnapshotBlobIDs(snap, map[string]string{
		"blob_1_1": hash1,
		"blob_1_2": hash2,
	})
	if err != nil {
		t.Fatalf("rewriteSnapshotBlobIDs: %v", err)
	}
	s := string(rewritten)
	if strings.Contains(s, "blob_1_1") || strings.Contains(s, "blob_1_2") {
		t.Fatalf("rewritten snapshot still contains worker blob_id: %s", s)
	}
	if strings.Count(s, hash1) != 3 || strings.Count(s, hash2) != 3 {
		t.Fatalf("rewritten snapshot hash counts = (%d, %d), want (3, 3): %s", strings.Count(s, hash1), strings.Count(s, hash2), s)
	}
	if strings.Contains(s, "\ufffd") || strings.Contains(strings.ToLower(s), `\ufffd`) {
		t.Fatalf("rewritten snapshot corrupted lone UTF-16 surrogate into U+FFFD: %s", s)
	}
	if !strings.Contains(strings.ToLower(s), `\ud83d`) || !strings.Contains(strings.ToLower(s), `\ude00`) {
		t.Fatalf("rewritten snapshot lost lone UTF-16 surrogate escapes: %s", s)
	}
	if !json.Valid(rewritten) {
		t.Fatalf("rewritten snapshot is invalid JSON: %s", s)
	}
}

func TestCodeModeBridge_FailedBlobQuotaCleansUpNewlyPublishedBlobs(t *testing.T) {
	t.Parallel()

	for _, inMemory := range []bool{true, false} {
		name := "disk"
		if inMemory {
			name = "memory"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sessionDir := ""
			if !inMemory {
				sessionDir = t.TempDir()
			}
			ws := NewWorkspaceStore(sessionDir)
			// Scale the 64 MiB session quota down 100x (640 KiB) so the exact
			// 40/24/16 MiB quota sequence runs in milliseconds under -race.
			ws.sessionQuota = 640 << 10

			// Seed a committed 400 KiB blob in g0.
			existingBytes := bytes.Repeat([]byte("A"), 400<<10)
			existingHash, _, err := ws.PutBlobStream(bytes.NewReader(existingBytes), MaxBlobBytes)
			if err != nil {
				t.Fatalf("PutBlobStream(400KiB): %v", err)
			}
			g0, err := ws.StageGeneration([]byte(`{"schema_version":1,"bindings":[]}`), []string{existingHash})
			if err != nil {
				t.Fatalf("StageGeneration(g0): %v", err)
			}
			if err := ws.PromoteHead(g0); err != nil {
				t.Fatalf("PromoteHead(g0): %v", err)
			}

			// Helper to stream a blob in 64 KiB chunks.
			streamBlob := func(epoch, cellGen uint64, reqID, blobID string, payload []byte, send func(codemodewire.Frame) error) {
				const chunkSz = 64 << 10
				for seq, off := 0, 0; off < len(payload); seq, off = seq+1, off+chunkSz {
					end := min(off+chunkSz, len(payload))
					f, _ := codemodewire.NewFrame(codemodewire.FrameBlobChunk, epoch, cellGen, reqID, codemodewire.BlobChunkPayload{
						BlobID:     blobID,
						Kind:       "string",
						Seq:        seq,
						DataBase64: base64.StdEncoding.EncodeToString(payload[off:end]),
						TotalBytes: len(payload),
						EOF:        end >= len(payload),
					})
					_ = send(f)
				}
			}

			// Cell 1 uploads 400 KiB (succeeds) then 300 KiB (400+300=700 KiB > 640 KiB
			// active quota -> fails). Cleanup must remove the orphaned 400 KiB blob so
			// Cell 2 can replace g0's 400 KiB blob with a different 400 KiB blob.
			blob40Fail := bytes.Repeat([]byte("B"), 400<<10)
			blob30Fail := bytes.Repeat([]byte("C"), 300<<10)
			blob40Replace := bytes.Repeat([]byte("D"), 400<<10)

			var cellNum atomic.Int32
			pool := NewWorkerPool(PoolConfig{
				MaxActiveCPU:   2,
				MaxLiveWorkers: 2,
				BuildID:        "blob-cleanup-test",
				SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
					return spawnScriptedWorker("blob-cleanup-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
						n := cellNum.Add(1)
						if n == 1 {
							streamBlob(epoch, eval.CellGen, eval.ReqID, "b40", blob40Fail, send)
							streamBlob(epoch, eval.CellGen, eval.ReqID, "b30", blob30Fail, send)
							snap := json.RawMessage(`{"schema_version":1,"bindings":[["x",{"$t":"blob","blob_id":"b40","kind":"string"}],["y",{"$t":"blob","blob_id":"b30","kind":"string"}]],"blobs":[{"id":"b40","kind":"string","bytes":409600},{"id":"b30","kind":"string","bytes":307200}]}`)
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
								OK:                true,
								WorkspaceSnapshot: snap,
								BlobIDs:           []string{"b40", "b30"},
							})
							_ = send(done)
							return
						}
						streamBlob(epoch, eval.CellGen, eval.ReqID, "b40next", blob40Replace, send)
						snap := json.RawMessage(`{"schema_version":1,"bindings":[["z",{"$t":"blob","blob_id":"b40next","kind":"string"}]],"blobs":[{"id":"b40next","kind":"string","bytes":409600}]}`)
						done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
							OK:                true,
							WorkspaceSnapshot: snap,
							BlobIDs:           []string{"b40next"},
						})
						_ = send(done)
					}), nil
				},
			})
			defer pool.Close()

			lease, err := pool.Acquire(context.Background(), "sess-blob-cleanup-"+name)
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}
			defer lease.Release()

			res1 := ExecuteCell(context.Background(), CellRequest{
				CellID:    "cell-quota-fail",
				CellGen:   1,
				Code:      "b1 = 40MiB; b2 = 30MiB;",
				Lease:     lease,
				Workspace: ws,
				Host:      &stubBridgeHost{},
			})
			if res1.WorkspaceGenID != "" {
				t.Fatalf("cell 1 unexpectedly staged gen %q despite 64 MiB quota overflow", res1.WorkspaceGenID)
			}

			// Existing committed 40 MiB blob must remain intact.
			if got, err := ws.ReadBlob(existingHash); err != nil || len(got) != len(existingBytes) {
				t.Fatalf("committed 40 MiB blob damaged after failed checkpoint: len=%d err=%v", len(got), err)
			}

			// Cell 2 replaces g0's 40 MiB blob with a different 40 MiB blob: succeeds
			// because cell 1's orphaned 40 MiB blob was cleaned up and active-set quota
			// allows a 40 MiB replacement while keeping g0 recoverable until PromoteHead.
			res2 := ExecuteCell(context.Background(), CellRequest{
				CellID:    "cell-quota-recover",
				CellGen:   2,
				Code:      "b3 = 40MiB;",
				Lease:     lease,
				Workspace: ws,
				Host:      &stubBridgeHost{},
			})
			if !res2.OK || res2.WorkspaceGenID == "" {
				t.Fatalf("cell 2 failed to stage 40 MiB replacement blob after cell 1 cleanup: ok=%v gen=%q output=%q", res2.OK, res2.WorkspaceGenID, res2.Output)
			}
			// Before PromoteHead, g0's committed 40 MiB blob is still recoverable.
			if got, err := ws.ReadBlob(existingHash); err != nil || len(got) != len(existingBytes) {
				t.Fatalf("committed 40 MiB blob missing before PromoteHead: len=%d err=%v", len(got), err)
			}
			// After PromoteHead, superseded g0 blob is reclaimed.
			if err := ws.PromoteHead(res2.WorkspaceGenID); err != nil {
				t.Fatalf("PromoteHead(res2): %v", err)
			}
			if _, err := ws.ReadBlob(existingHash); !errors.Is(err, ErrBlobNotFound) {
				t.Fatalf("superseded 40 MiB blob still present after PromoteHead (err=%v), want ErrBlobNotFound", err)
			}
		})
	}
}

func TestCodeModeBridge_ImageLimitAndPrivateEvidenceTaint(t *testing.T) {
	t.Parallel()

	t.Run("calling image() twice rejects second call with LimitError", func(t *testing.T) {
		t.Parallel()
		var firstResp, secondResp codemodewire.HostResponsePayload

		pool := NewWorkerPool(PoolConfig{
			MaxActiveCPU:   2,
			MaxLiveWorkers: 2,
			BuildID:        "img-test",
			SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("img-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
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

					img1, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_img1", codemodewire.HostCallPayload{
						Method: "image",
						Args:   json.RawMessage(`{"mediaRef":"` + ref1 + `"}`),
					})
					_ = send(img1)
					rf1, _ := fr.ReadFrame()
					_ = codemodewire.DecodePayload(rf1, &firstResp)

					img2, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_img2", codemodewire.HostCallPayload{
						Method: "image",
						Args:   json.RawMessage(`{"mediaRef":"` + ref2 + `"}`),
					})
					_ = send(img2)
					rf2, _ := fr.ReadFrame()
					_ = codemodewire.DecodePayload(rf2, &secondResp)

					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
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

func TestDecodeArtifactArgs_StrictJSON(t *testing.T) {
	t.Parallel()
	omitted, err := decodeArtifactArgs([]byte(`{"op":"read","ref":"artifact:1","maxBytes":4096}`))
	if err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	if omitted.OffsetBytes != nil {
		t.Fatalf("omitted offsetBytes decoded as %d, want nil", *omitted.OffsetBytes)
	}
	if explicitZero, err := decodeArtifactArgs([]byte(`{"op":"read","ref":"job:1","offsetBytes":0}`)); err != nil || explicitZero.OffsetBytes == nil || *explicitZero.OffsetBytes != 0 {
		t.Fatalf("explicit offsetBytes=0 decoded as (%+v, %v), want non-nil pointer to 0", explicitZero.OffsetBytes, err)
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

func TestExecuteCell_HookStopPreventsReplyAndWorkspaceCheckpoint(t *testing.T) {
	t.Parallel()

	// Run multiple iterations with concurrent frame traffic so hookStopCh and
	// replyCh are simultaneously ready when ExecuteCell's select executes.
	for iter := range 50 {
		ws := NewWorkspaceStore("")
		var receivedReply atomic.Bool
		pool := NewWorkerPool(PoolConfig{
			BuildID: "hook-stop-race",
			SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
				return spawnScriptedWorker("hook-stop-race", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-read-stop", codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"read_file","args":{"file_path":"a.txt"}}`),
					})
					_ = send(hc)
					// Emit cell_output frames so the host select loop processes frameCh
					// while the host-call goroutine buffers both hookStopCh and replyCh.
					for range 16 {
						outF, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{
							Channel: "stdout",
							Data:    "progress\n",
						})
						_ = send(outF)
					}
					for {
						rf, err := fr.ReadFrame()
						if err != nil {
							return
						}
						switch rf.Type {
						case codemodewire.FrameHostResponse:
							// Simulate JS immediately mutating a workspace binding and completing
							// the cell if the host mistakenly delivers a reply after hook stop.
							receivedReply.Store(true)
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
								OK:                true,
								Result:            json.RawMessage(`"mutated"`),
								WorkspaceSnapshot: json.RawMessage(`{"mutated":true}`),
							})
							_ = send(done)
							return
						case codemodewire.FrameCancelCell:
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
								OK:        false,
								ErrorCode: "hook_stopped",
								Error:     "canceled by hook",
							})
							_ = send(done)
							return
						}
					}
				}), nil
			},
		})

		lease, err := pool.Acquire(context.Background(), fmt.Sprintf("sess-hook-stop-%d", iter))
		if err != nil {
			pool.Close()
			t.Fatalf("iter %d Acquire: %v", iter, err)
		}

		res := ExecuteCell(context.Background(), CellRequest{
			CellID:    fmt.Sprintf("cell-hook-stop-%d", iter),
			CellGen:   1,
			Code:      "await tools.read_file({file_path:'a.txt'}); var mutated = true;",
			Lease:     lease,
			Workspace: ws,
			Host: &stubBridgeHost{
				execTool: func(_ context.Context, req BridgeToolRequest) BridgeToolResult {
					return BridgeToolResult{
						OK:             true,
						Value:          map[string]any{"content": "secret"},
						HookStopped:    true,
						HookStopReason: "stopped by post-tool hook",
						Record: schema.CodeToolCallRecord{
							CallID: req.CallID,
							Tool:   "read_file",
							OK:     true,
						},
					}
				},
			},
		})
		if res.DiscardWorker {
			lease.Discard()
		} else {
			lease.Release()
		}
		pool.Close()

		if receivedReply.Load() {
			t.Fatalf("iter %d: host sent HostResponse after PostToolUse requested stop", iter)
		}
		if res.OK || !res.HookStopped || res.ErrorCode != "hook_stopped" || !res.DiscardWorker {
			t.Fatalf("iter %d: res = {OK:%v HookStopped:%v ErrorCode:%q DiscardWorker:%v}, want canceled hook_stopped discard",
				iter, res.OK, res.HookStopped, res.ErrorCode, res.DiscardWorker)
		}
		if len(res.Evidence.ToolCalls) != 1 || res.Evidence.ToolCalls[0].Tool != "read_file" {
			t.Fatalf("iter %d: Evidence.ToolCalls = %+v, want read_file retained", iter, res.Evidence.ToolCalls)
		}
		if res.Evidence.WorkspaceGenID != "" {
			t.Fatalf("iter %d: hook-stopped cell unexpectedly staged workspace generation %q", iter, res.Evidence.WorkspaceGenID)
		}
	}
}

func TestExecuteCell_ResponseTooLargePreservesArtifactRef(t *testing.T) {
	t.Parallel()

	var bigResp, smallResp codemodewire.HostResponsePayload
	pool := NewWorkerPool(PoolConfig{
		BuildID: "resp-too-large-art",
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("resp-too-large-art", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				call := func(reqID, name string) codemodewire.HostResponsePayload {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, reqID, codemodewire.HostCallPayload{
						Method: "tool",
						Args:   json.RawMessage(`{"name":"` + name + `","args":{"pattern":"**/*"}}`),
					})
					_ = send(hc)
					rf, _ := fr.ReadFrame()
					var hr codemodewire.HostResponsePayload
					_ = codemodewire.DecodePayload(rf, &hr)
					return hr
				}
				bigResp = call("hc-glob-big", "glob")
				smallResp = call("hc-glob-small", "glob")
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-resp-too-large")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-resp-too-large",
		CellGen: 1,
		Code:    "await tools.glob({pattern:'**/*'});",
		Lease:   lease,
		Host: &stubBridgeHost{
			execTool: func(_ context.Context, req BridgeToolRequest) BridgeToolResult {
				if req.CallID == "hc-glob-big" {
					return BridgeToolResult{
						OK:          true,
						ArtifactRef: "artifact:glob_big_1",
						Value:       map[string]any{"paths": []string{strings.Repeat("p", codemodewire.MaxFrameBytes)}},
						Record:      schema.CodeToolCallRecord{CallID: req.CallID, Tool: "glob", OK: true},
					}
				}
				return BridgeToolResult{
					OK:     true,
					Value:  map[string]any{"paths": []string{"a.go", "b.go"}},
					Record: schema.CodeToolCallRecord{CallID: req.CallID, Tool: "glob", OK: true},
				}
			},
		},
	})
	if !res.OK {
		t.Fatalf("ExecuteCell failed: status=%q err=%q", res.Status, res.ErrorMessage)
	}
	if bigResp.OK || bigResp.Error == nil || bigResp.Error.Code != "response_too_large" {
		t.Fatalf("bigResp = %+v, want response_too_large ToolError", bigResp)
	}
	var env struct {
		Tool        string `json:"tool"`
		ArtifactRef string `json:"artifactRef"` //nolint:tagliatelle // JS ToolError structured payload is camelCase
	}
	if err := json.Unmarshal(bigResp.Error.StructuredContent, &env); err != nil {
		t.Fatalf("bigResp.Error.StructuredContent = %q: %v", string(bigResp.Error.StructuredContent), err)
	}
	if env.ArtifactRef != "artifact:glob_big_1" || env.Tool != "glob" {
		t.Fatalf("response_too_large structured payload = %+v, want tool=glob artifactRef=artifact:glob_big_1", env)
	}
	if !strings.Contains(bigResp.Error.Message, "artifact:glob_big_1") {
		t.Fatalf("response_too_large message %q missing artifactRef", bigResp.Error.Message)
	}
	if !smallResp.OK || !strings.Contains(string(smallResp.Result), `"a.go"`) {
		t.Fatalf("smallResp = %+v, want preserved structured glob response", smallResp)
	}
}

func TestExecuteCell_LLMQueryLimitsAndEvidence(t *testing.T) {
	t.Parallel()

	var (
		okResp, overPromptResp, overCountResp codemodewire.HostResponsePayload
	)
	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        "llm-limits-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("llm-limits-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				call := func(reqID, method string, args any) codemodewire.HostResponsePayload {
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
				overPromptResp = call("hc_q0", "llm_query", map[string]any{"prompt": strings.Repeat("x", 25)})
				okResp = call("hc_q1", "llm_query", map[string]any{"prompt": "hi", "intent": "Greet", "phase": "p1"})
				overCountResp = call("hc_q2", "llm_query", map[string]any{"prompt": "second"})
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-llm-limits")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	cacheRead := 8
	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-llm-limits",
		CellGen: 1,
		Code:    "return 1",
		Lease:   lease,
		Limits: CellLimits{
			MaxLLMQueries:     1,
			MaxLLMPromptChars: 16,
		},
		Host: &stubBridgeHost{
			llmQuery: func(ctx context.Context, req BridgeLLMRequest) BridgeLLMResult {
				return BridgeLLMResult{
					Text:           "hello back",
					RequestedRoute: "fast",
					ActualRoute:    "openai/gpt-mini",
					AttemptGroupID: "ag_1",
					Usage:          llm.Usage{InputTokens: 20, OutputTokens: 10, CacheReadTokens: &cacheRead, TotalTokens: 38},
					DurationMS:     14,
				}
			},
		},
	})
	if !res.OK {
		t.Fatalf("ExecuteCell failed: %+v", res)
	}
	if !okResp.OK || string(okResp.Result) != `"hello back"` {
		t.Fatalf("okResp = %+v, want OK \"hello back\"", okResp)
	}
	if overPromptResp.OK || overPromptResp.Error == nil || overPromptResp.Error.Name != "LimitError" || overPromptResp.Error.Code != "max_llm_prompt_chars" {
		t.Fatalf("overPromptResp = %+v, want LimitError(max_llm_prompt_chars)", overPromptResp)
	}
	if overCountResp.OK || overCountResp.Error == nil || overCountResp.Error.Name != "LimitError" || overCountResp.Error.Code != "max_llm_queries" {
		t.Fatalf("overCountResp = %+v, want LimitError(max_llm_queries)", overCountResp)
	}
	if len(res.Evidence.LLMCalls) != 1 || res.Evidence.LLMCalls[0].ActualRoute != "openai/gpt-mini" ||
		res.Evidence.LLMCalls[0].CacheReadTokens != 8 || res.Evidence.LLMCalls[0].TotalTokens != 38 ||
		res.Evidence.LLMCalls[0].Intent != "Greet" || res.Evidence.LLMCalls[0].Phase != "p1" {
		t.Fatalf("Evidence.LLMCalls = %+v", res.Evidence.LLMCalls)
	}
}

func TestClassifyLLMErrorResponseOutputTruncated(t *testing.T) {
	t.Parallel()

	resp := classifyLLMErrorResponse(fmt.Errorf("query failed: %w", singlecall.ErrOutputTruncated), "partial reply")
	if resp.OK {
		t.Fatalf("resp = %+v, want a tool error", resp)
	}
	if resp.Error == nil || resp.Error.Name != "ToolError" || resp.Error.Code != "output_truncated" {
		t.Fatalf("resp.Error = %+v, want ToolError(output_truncated)", resp.Error)
	}
	//nolint:tagliatelle // Decodes camelCase fields of the JS ToolError envelope.
	var env struct {
		Tool              string `json:"tool"`
		StructuredContent struct {
			PartialText string `json:"partial_text"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(resp.Error.StructuredContent, &env); err != nil {
		t.Fatalf("StructuredContent = %q: %v", string(resp.Error.StructuredContent), err)
	}
	if env.Tool != "llm.query" || env.StructuredContent.PartialText != "partial reply" {
		t.Fatalf("structured payload = %+v, want tool llm.query with partial_text", env)
	}
}

func TestCodeModeBridge_AgentCallsRecordEvidenceAndLaunchedHandles(t *testing.T) {
	t.Parallel()
	pool := NewWorkerPool(PoolConfig{
		BuildID: "agent-evidence",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("agent-evidence", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				call := func(method string, args string) codemodewire.HostResponsePayload {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-"+method, codemodewire.HostCallPayload{
						Method: method,
						Args:   json.RawMessage(args),
					})
					_ = send(hc)
					rf, err := fr.ReadFrame()
					if err != nil {
						return codemodewire.HostResponsePayload{}
					}
					var hr codemodewire.HostResponsePayload
					_ = codemodewire.DecodePayload(rf, &hr)
					return hr
				}
				if hr := call("agent_run", `{"prompt":"do work","intent":"run-intent","phase":"run-phase"}`); !hr.OK {
					return
				}
				if hr := call("agent_spawn", `{"prompt":"background"}`); !hr.OK {
					return
				}
				if hr := call("agent_wait", `{"id":"dlg_spawn"}`); !hr.OK {
					return
				}
				if hr := call("agent_stop", `{"id":"dlg_spawn"}`); !hr.OK {
					return
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK:         true,
					ResultText: "done",
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.AcquireWithInit(context.Background(), "sess-agent-evidence", nil)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	var stopMu sync.Mutex
	stoppedID := ""
	host := &stubBridgeHost{
		agentRun: func(_ context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error) {
			return BridgeAgentResult{
				DelegateID: "dlg_run",
				Status:     "completed",
				Text:       "ran",
				Record: &schema.CodeAgentCallRecord{
					DelegateID: "dlg_run",
					Intent:     req.Intent,
					Phase:      req.Phase,
					Status:     "completed",
					Mutated:    true,
				},
			}, nil
		},
		agentSpawn: func(context.Context, BridgeAgentRunRequest) (BridgeAgentSpawnResult, error) {
			return BridgeAgentSpawnResult{ID: "dlg_spawn", TranscriptRef: "delegate:dlg_spawn"}, nil
		},
		agentWait: func(_ context.Context, id string) (BridgeAgentResult, error) {
			return BridgeAgentResult{
				DelegateID: id,
				Status:     "completed",
				Text:       "waited",
				Record:     &schema.CodeAgentCallRecord{DelegateID: id, Status: "completed"},
			}, nil
		},
		agentStop: func(_ context.Context, id string) (any, error) {
			stopMu.Lock()
			stoppedID = id
			stopMu.Unlock()
			return map[string]any{"stopped": true}, nil
		},
	}

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-agent-evidence",
		CellGen: 1,
		Code:    "await agents.run({prompt:'do work'}); const h = await agents.spawn({prompt:'bg'}); await h.wait(); await h.stop();",
		Lease:   lease,
		Host:    host,
	})
	if !res.OK {
		t.Fatalf("cell failed: status=%q err=%q", res.Status, res.ErrorMessage)
	}
	if len(res.Evidence.AgentCalls) != 2 {
		t.Fatalf("Evidence.AgentCalls len = %d, want 2 (run + wait)", len(res.Evidence.AgentCalls))
	}
	if got := res.Evidence.AgentCalls[0]; got.DelegateID != "dlg_run" || got.Intent != "run-intent" || got.Phase != "run-phase" || !got.Mutated {
		t.Fatalf("run record = %+v, want dlg_run with intent/phase and Mutated", got)
	}
	if got := res.Evidence.AgentCalls[1].DelegateID; got != "dlg_spawn" {
		t.Fatalf("wait record delegate = %q, want dlg_spawn", got)
	}
	if len(res.LaunchedHandles) != 1 || res.LaunchedHandles[0] != "dlg_spawn" {
		t.Fatalf("LaunchedHandles = %v, want [dlg_spawn]", res.LaunchedHandles)
	}
	stopMu.Lock()
	defer stopMu.Unlock()
	if stoppedID != "dlg_spawn" {
		t.Fatalf("AgentStop id = %q, want dlg_spawn", stoppedID)
	}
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

	lease, err := pool.AcquireWithInit(context.Background(), "sess-spawn-timeout", nil)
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

// TestCodeModeBridge_AgentRunHandsOffCPUPermitToChild proves a cell suspended
// awaiting agents.run releases its CPU permit so a recursive run_code child on
// the same pool with MaxActiveCPU=1 can acquire it instead of deadlocking.
func TestCodeModeBridge_AgentRunHandsOffCPUPermitToChild(t *testing.T) {
	t.Parallel()

	const (
		parentCode = "return await agents.run({ prompt: 'child' });"
		childCode  = "return 41 + 1;"
	)
	childRan := make(chan struct{})
	var childOnce sync.Once

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1,
		MaxLiveWorkers: 4,
		BuildID:        "cpu-handoff-test",
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("cpu-handoff-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				var evalPayload codemodewire.EvalCellPayload
				_ = codemodewire.DecodePayload(eval, &evalPayload)
				if evalPayload.Code != parentCode {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{Data: "42"})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
					return
				}
				call, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-agent-run", codemodewire.HostCallPayload{
					Method: "agent_run",
					Args:   json.RawMessage(`{"prompt":"child"}`),
				})
				if err := send(call); err != nil {
					return
				}
				if _, err := fr.ReadFrame(); err != nil {
					return
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	host := &stubBridgeHost{agentRun: func(ctx context.Context, req BridgeAgentRunRequest) (BridgeAgentResult, error) {
		childLease, err := pool.AcquireWithInit(ctx, "child-session", nil)
		if err != nil {
			return BridgeAgentResult{}, err
		}
		defer childLease.Release()
		childRes := ExecuteCell(ctx, CellRequest{
			CellID:  "child-cell",
			CellGen: 1,
			Code:    childCode,
			Lease:   childLease,
			Host:    &stubBridgeHost{},
		})
		if !childRes.OK {
			return BridgeAgentResult{}, fmt.Errorf("child cell failed: %s", childRes.ErrorMessage)
		}
		childOnce.Do(func() { close(childRan) })
		return BridgeAgentResult{Text: "42", Status: "completed"}, nil
	}}

	parentLease, err := pool.Acquire(context.Background(), "parent-session")
	if err != nil {
		t.Fatalf("Acquire(parent): %v", err)
	}
	defer parentLease.Release()

	// TRIPWIRE: the permit handoff completes immediately; 3s only fires on the MaxActiveCPU=1 deadlock.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res := ExecuteCell(ctx, CellRequest{
		CellID:    "parent-cell",
		CellGen:   1,
		Code:      parentCode,
		TimeoutMS: 60000,
		Lease:     parentLease,
		Host:      host,
	})
	if !res.OK {
		t.Fatalf("parent cell failed: %q", res.ErrorMessage)
	}
	select {
	case <-childRan:
	default:
		t.Fatal("child never executed on the shared worker pool")
	}
}

func TestCodeModeBridge_AgentCallsHandOffCPUPermitToChild(t *testing.T) {
	t.Parallel()
	const childCode = "return 41 + 1;"
	cases := []struct {
		name       string
		parentCode string
		method     string
		reqID      string
		args       string
		send       bool
	}{
		{
			name:       "agent_run",
			parentCode: "return await agents.run({ prompt: 'child' });",
			method:     "agent_run",
			reqID:      "hc-agent-run",
			args:       `{"prompt":"child"}`,
		},
		{
			name:       "agent_send",
			parentCode: "return await agents.send('dlg_1', 'child');",
			method:     "agent_send",
			reqID:      "hc-agent-send",
			args:       `{"delegate_id":"dlg_1","message":"child"}`,
			send:       true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			childRan := make(chan struct{})
			var childOnce sync.Once
			buildID := "cpu-handoff-" + tc.name
			pool := NewWorkerPool(PoolConfig{
				MaxActiveCPU:   1,
				MaxLiveWorkers: 4,
				BuildID:        buildID,
				SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
					return spawnScriptedWorker(buildID, func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
						var evalPayload codemodewire.EvalCellPayload
						_ = codemodewire.DecodePayload(eval, &evalPayload)
						if evalPayload.Code != tc.parentCode {
							out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{Data: "42"})
							_ = send(out)
							done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
							_ = send(done)
							return
						}
						call, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, tc.reqID, codemodewire.HostCallPayload{
							Method: tc.method,
							Args:   json.RawMessage(tc.args),
						})
						if err := send(call); err != nil {
							return
						}
						if _, err := fr.ReadFrame(); err != nil {
							return
						}
						done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
						_ = send(done)
					}), nil
				},
			})
			defer pool.Close()

			childResult := func(ctx context.Context) (BridgeAgentResult, error) {
				childLease, err := pool.AcquireWithInit(ctx, "child-session", nil)
				if err != nil {
					return BridgeAgentResult{}, err
				}
				defer childLease.Release()
				childRes := ExecuteCell(ctx, CellRequest{
					CellID:  "child-cell",
					CellGen: 1,
					Code:    childCode,
					Lease:   childLease,
					Host:    &stubBridgeHost{},
				})
				if !childRes.OK {
					return BridgeAgentResult{}, fmt.Errorf("child cell failed: %s", childRes.ErrorMessage)
				}
				childOnce.Do(func() { close(childRan) })
				return BridgeAgentResult{Text: "42", Status: "completed"}, nil
			}
			host := &stubBridgeHost{}
			if tc.send {
				host.agentSend = func(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
					result, err := childResult(ctx)
					if err != nil {
						return BridgeAgentResult{}, err
					}
					result.DelegateID = req.DelegateID
					return result, nil
				}
			} else {
				host.agentRun = func(ctx context.Context, _ BridgeAgentRunRequest) (BridgeAgentResult, error) {
					return childResult(ctx)
				}
			}

			parentLease, err := pool.Acquire(context.Background(), "parent-session")
			if err != nil {
				t.Fatalf("Acquire(parent): %v", err)
			}
			defer parentLease.Release()

			// TRIPWIRE: the permit handoff completes immediately; 3s only fires on the MaxActiveCPU=1 deadlock.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			res := ExecuteCell(ctx, CellRequest{
				CellID:    "parent-cell",
				CellGen:   1,
				Code:      tc.parentCode,
				TimeoutMS: 60000,
				Lease:     parentLease,
				Host:      host,
			})
			if !res.OK {
				t.Fatalf("parent cell failed: %q", res.ErrorMessage)
			}
			select {
			case <-childRan:
			default:
				t.Fatal("child never executed on the shared worker pool")
			}
		})
	}
}

func TestCodeModeBridge_AgentSendRecordsEvidenceAndForwardsRequest(t *testing.T) {
	t.Parallel()
	pool := NewWorkerPool(PoolConfig{
		BuildID: "agent-send-evidence",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("agent-send-evidence", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-send", codemodewire.HostCallPayload{
					Method: "agent_send",
					Args:   json.RawMessage(`{"delegate_id":"dlg_1","message":"follow up","timeout_ms":4321,"intent":"resume-intent","phase":"resume-phase"}`),
				})
				_ = send(hc)
				if _, err := fr.ReadFrame(); err != nil {
					return
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true, ResultText: "done"})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-agent-send")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	var gotReq BridgeAgentSendRequest
	var hookWired bool
	host := &stubBridgeHost{agentSend: func(_ context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
		gotReq = req
		hookWired = req.OnHookStop != nil
		return BridgeAgentResult{
			DelegateID: req.DelegateID,
			Status:     "completed",
			Text:       "resumed",
			Record: &schema.CodeAgentCallRecord{
				DelegateID: req.DelegateID,
				Intent:     req.Intent,
				Phase:      req.Phase,
				Status:     "completed",
			},
		}, nil
	}}

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-agent-send",
		CellGen: 1,
		Code:    `return await agents.send("dlg_1", "follow up", {timeout_ms: 4321, intent: "resume-intent", phase: "resume-phase"});`,
		Lease:   lease,
		Host:    host,
	})
	if !res.OK {
		t.Fatalf("cell failed: status=%q err=%q", res.Status, res.ErrorMessage)
	}
	if gotReq.DelegateID != "dlg_1" || gotReq.Message != "follow up" || gotReq.TimeoutMS != 4321 || gotReq.Intent != "resume-intent" || gotReq.Phase != "resume-phase" {
		t.Fatalf("AgentSend request = %+v, want forwarded delegate/message/timeout/intent/phase", gotReq)
	}
	if !hookWired {
		t.Fatal("AgentSend received nil OnHookStop")
	}
	if len(res.Evidence.AgentCalls) != 1 {
		t.Fatalf("Evidence.AgentCalls len = %d, want 1", len(res.Evidence.AgentCalls))
	}
	if got := res.Evidence.AgentCalls[0]; got.DelegateID != "dlg_1" || got.Intent != "resume-intent" || got.Phase != "resume-phase" {
		t.Fatalf("agents.send record = %+v, want dlg_1 with intent/phase", got)
	}
}

func TestCodeModeBridge_AgentSendEnforcesMaxAgentRuns(t *testing.T) {
	t.Parallel()
	pool := NewWorkerPool(PoolConfig{
		BuildID: "agent-send-limit",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("agent-send-limit", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				call := func(reqID string) codemodewire.HostResponsePayload {
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, reqID, codemodewire.HostCallPayload{
						Method: "agent_send",
						Args:   json.RawMessage(`{"delegate_id":"dlg_1","message":"again"}`),
					})
					_ = send(hc)
					rf, err := fr.ReadFrame()
					if err != nil {
						return codemodewire.HostResponsePayload{}
					}
					var hr codemodewire.HostResponsePayload
					_ = codemodewire.DecodePayload(rf, &hr)
					return hr
				}
				first := call("hc-send-1")
				second := call("hc-send-2")
				code := ""
				if second.Error != nil {
					code = second.Error.Code
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: first.OK, ResultText: code})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	lease, err := pool.Acquire(context.Background(), "sess-agent-send-limit")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-agent-send-limit",
		CellGen: 1,
		Code:    "await agents.send('dlg_1', 'once'); await agents.send('dlg_1', 'twice');",
		Lease:   lease,
		Host: &stubBridgeHost{agentSend: func(_ context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
			return BridgeAgentResult{DelegateID: req.DelegateID, Status: "completed"}, nil
		}},
		Limits: CellLimits{MaxAgentRuns: 1},
	})
	if !res.OK {
		t.Fatalf("cell failed before the limit: status=%q err=%q", res.Status, res.ErrorMessage)
	}
	if !strings.Contains(res.FullOutput, "max_agent_runs") {
		t.Fatalf("second agents.send error code missing from output %q, want max_agent_runs", res.FullOutput)
	}
}

// TestCodeModeBridge_AgentSendHandsOffCPUPermitToChild proves a cell suspended
// awaiting agents.send releases its CPU permit so the resumed child's run_code
// can acquire the single permit instead of deadlocking.
func TestCodeModeBridge_AgentSendHandsOffCPUPermitToChild(t *testing.T) {
	t.Parallel()

	const (
		parentCode = "return await agents.send('dlg_1', 'child');"
		childCode  = "return 41 + 1;"
	)
	childRan := make(chan struct{})
	var childOnce sync.Once

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1,
		MaxLiveWorkers: 4,
		BuildID:        "send-cpu-handoff-test",
		SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("send-cpu-handoff-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				var evalPayload codemodewire.EvalCellPayload
				_ = codemodewire.DecodePayload(eval, &evalPayload)
				if evalPayload.Code != parentCode {
					out, _ := codemodewire.NewFrame(codemodewire.FrameCellOutput, epoch, eval.CellGen, eval.ReqID, codemodewire.CellOutputPayload{Data: "42"})
					_ = send(out)
					done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
					_ = send(done)
					return
				}
				call, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc-agent-send", codemodewire.HostCallPayload{
					Method: "agent_send",
					Args:   json.RawMessage(`{"delegate_id":"dlg_1","message":"child"}`),
				})
				if err := send(call); err != nil {
					return
				}
				if _, err := fr.ReadFrame(); err != nil {
					return
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{OK: true})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	host := &stubBridgeHost{agentSend: func(ctx context.Context, req BridgeAgentSendRequest) (BridgeAgentResult, error) {
		childLease, err := pool.AcquireWithInit(ctx, "child-session", nil)
		if err != nil {
			return BridgeAgentResult{}, err
		}
		defer childLease.Release()
		childRes := ExecuteCell(ctx, CellRequest{
			CellID:  "child-cell",
			CellGen: 1,
			Code:    childCode,
			Lease:   childLease,
			Host:    &stubBridgeHost{},
		})
		if !childRes.OK {
			return BridgeAgentResult{}, fmt.Errorf("child cell failed: %s", childRes.ErrorMessage)
		}
		childOnce.Do(func() { close(childRan) })
		return BridgeAgentResult{DelegateID: req.DelegateID, Text: "42", Status: "completed"}, nil
	}}

	parentLease, err := pool.Acquire(context.Background(), "parent-session")
	if err != nil {
		t.Fatalf("Acquire(parent): %v", err)
	}
	defer parentLease.Release()

	// TRIPWIRE: the permit handoff completes immediately; 3s only fires on the MaxActiveCPU=1 deadlock.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res := ExecuteCell(ctx, CellRequest{
		CellID:    "parent-cell",
		CellGen:   1,
		Code:      parentCode,
		TimeoutMS: 60000,
		Lease:     parentLease,
		Host:      host,
	})
	if !res.OK {
		t.Fatalf("parent cell failed: %q", res.ErrorMessage)
	}
	select {
	case <-childRan:
	default:
		t.Fatal("child never executed on the shared worker pool")
	}
}
