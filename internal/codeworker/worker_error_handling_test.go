package codeworker_test

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_Over4MiBThrownErrorReturnsBoundedCellDoneAndKeepsWorkerAlive
// checks that a huge thrown error is truncated in cell_done and the worker
// remains usable for later cells.
func TestWorker_Over4MiBThrownErrorReturnsBoundedCellDoneAndKeepsWorkerAlive(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-big-err", 1)
	h.initOK(nil, nil)
	evalOld := func(cellGen uint64, code string) codemodewire.CellDonePayload {
		h.send(codemodewire.FrameEvalCell, cellGen, "cell", codemodewire.EvalCellPayload{Code: code})
		blobs := make(map[string]struct {
			kind string
			data []byte
		})
		bufs := make(map[string]*bytes.Buffer)
		kinds := make(map[string]string)
		for {
			f := h.readFrame()
			switch f.Type {
			case codemodewire.FrameBlobChunk:
				var ch codemodewire.BlobChunkPayload
				if err := codemodewire.DecodePayload(f, &ch); err != nil {
					h.t.Fatalf("decode blob_chunk: %v", err)
				}
				raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
				if err != nil {
					h.t.Fatalf("base64 decode blob_chunk: %v", err)
				}
				if bufs[ch.BlobID] == nil {
					bufs[ch.BlobID] = &bytes.Buffer{}
					kinds[ch.BlobID] = ch.Kind
				}
				bufs[ch.BlobID].Write(raw)
				if ch.EOF {
					blobs[ch.BlobID] = struct {
						kind string
						data []byte
					}{kind: kinds[ch.BlobID], data: append([]byte(nil), bufs[ch.BlobID].Bytes()...)}
				}
			case codemodewire.FrameCellOutput:
				// ignore output frames in simple helper
			case codemodewire.FrameCellDone:
				if f.CellGen != cellGen {
					h.t.Fatalf("cell_done cell_gen = %d, want %d", f.CellGen, cellGen)
				}
				var done codemodewire.CellDonePayload
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					h.t.Fatalf("decode cell_done: %v", err)
				}
				_ = blobs
				return done
			default:
				h.t.Fatalf("unexpected frame %q during simple eval", f.Type)
			}
		}
	}
	done1 := evalOld(1, `throw new Error("E".repeat(4_500_000));`)
	if done1.OK || done1.ErrorCode != codemodewire.ErrCodeRuntime {
		t.Fatalf("big error cell_done = ok:%v code:%q, want ok=false code=runtime_error", done1.OK, done1.ErrorCode)
	}
	if !strings.Contains(done1.Error, "truncated") {
		t.Fatalf("expected truncated indicator in bounded error, got len=%d", len(done1.Error))
	}
	// Worker must stay alive for the next cell.
	done2 := evalOld(2, `return "alive-after-big-error";`)
	if !done2.OK || string(done2.Result) != `"alive-after-big-error"` {
		t.Fatalf("follow-up cell after big error = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
	}
}

// TestWorker_NullPrototypeDictionaryWithBigIntRejectsCleanly checks that
// returning a null-prototype object holding a BigInt fails as a runtime error
// instead of an unsettled promise.
func TestWorker_NullPrototypeDictionaryWithBigIntRejectsCleanly(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-null-proto", 1)
	h.initOK(nil, nil)
	done, _ := h.evalSimple(1, `
		const dict = Object.create(null);
		dict.n = 1n;
		return dict;
	`)
	if done.OK {
		t.Fatalf("expected runtime error, got ok result: %s", string(done.Result))
	}
	if done.ErrorCode != "runtime_error" {
		t.Fatalf("ErrorCode = %q, want runtime_error (err: %q)", done.ErrorCode, done.Error)
	}
}
