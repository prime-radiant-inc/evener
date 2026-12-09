package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
)

// TestCodeModeBridge_OversizedFSReplyAnswersEFBIG pins the wire frame
// boundary: an fs reply whose payload alone squeaks under the frame cap but
// whose full encoded envelope exceeds it must still answer the cell with a
// catchable EFBIG error. The payload-only guard used to pass such replies,
// the frame writer then refused the whole frame, and the cell died with
// frame_too_large while the worker never saw any reply.
func TestCodeModeBridge_OversizedFSReplyAnswersEFBIG(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	pool := NewWorkerPool(PoolConfig{
		MaxActiveCPU:   1,
		MaxLiveWorkers: 1,
		BuildID:        "bridge-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnScriptedWorker("bridge-test", func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, "hc_big", codemodewire.HostCallPayload{
					Method: codemodewire.MethodFS,
					Args:   json.RawMessage(`{"op":"readFile","path":"big.txt"}`),
				})
				_ = send(hc)
				// The cell only settles after the fs reply arrives: a catchable
				// EFBIG answers the call, a lost reply hangs the cell.
				sawCode := ""
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						break
					}
					if f.Type != codemodewire.FrameHostResponse || f.ReqID != "hc_big" {
						continue
					}
					var rep codemodewire.HostResponsePayload
					if codemodewire.DecodePayload(f, &rep) == nil && !rep.OK && rep.Error != nil {
						sawCode = rep.Error.Code
					}
					break
				}
				done := codemodewire.CellDonePayload{Manifest: []codemodewire.ManifestEntry{}}
				if sawCode == "EFBIG" {
					done.OK = true
				} else {
					done.Error = "fs reply observed as: " + sawCode
				}
				doneFrame, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, done)
				_ = send(doneFrame)
			}), nil
		},
	})
	defer pool.Close()

	host := &stubBridgeHost{
		fsOp: func(ctx context.Context, req codemodewire.FSCallPayload) (any, error) {
			// The payload alone fits the cap; the full frame envelope does not.
			return map[string]any{"data": strings.Repeat("a", 4_194_230)}, nil
		},
	}

	lease, err := pool.Acquire(context.Background(), "sess-fs-efbig")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lease.Release()

	res := ExecuteCell(context.Background(), CellRequest{
		CellID:  "cell-fs-efbig",
		CellGen: 1,
		Code:    "fs.readFileSync('big.txt')",
		Lease:   lease,
		Host:    host,
	})
	if !res.OK {
		t.Fatalf("cell result = ok:%v status:%q code:%q err:%q, want the oversized read answered with a catchable EFBIG", res.OK, res.Status, res.ErrorCode, res.ErrorMessage)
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
		fsOp: func(ctx context.Context, req codemodewire.FSCallPayload) (any, error) {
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
