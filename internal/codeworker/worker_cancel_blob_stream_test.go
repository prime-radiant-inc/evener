package codeworker_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_CancelDuringFinalBlobChunkAbortsCellAndOmitsCheckpoint checks that
// cancelling while the worker streams the final spilled blob chunk interrupts
// the cell, publishes no checkpoint, and keeps the worker usable.
func TestWorker_CancelDuringFinalBlobChunkAbortsCellAndOmitsCheckpoint(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-cancel-blob", 1)
	h.initOK(nil, nil)

	// 400 KiB Uint8Array spills into 2 blob chunks (256 KiB + 144 KiB).
	h.send(codemodewire.FrameEvalCell, 1, "c-cancel-blob", codemodewire.EvalCellPayload{
		Code: `const big = new Uint8Array(400 * 1024); big[0] = 7; return "done";`,
	})

	// Read first chunk (non-EOF). The worker then blocks writing the final chunk
	// onto the synchronous io.Pipe().
	f1 := h.readFrame()
	if f1.Type != codemodewire.FrameBlobChunk {
		t.Fatalf("first frame = %q, want blob_chunk", f1.Type)
	}
	var ch1 codemodewire.BlobChunkPayload
	if err := codemodewire.DecodePayload(f1, &ch1); err != nil {
		t.Fatalf("decode chunk 1: %v", err)
	}
	if ch1.EOF {
		t.Fatalf("expected multi-chunk spill, chunk 1 already EOF")
	}

	// Deliver FrameCancelCell(1) while the worker is blocked writing chunk 2,
	// then send a second harmless FrameCancelCell(0) so the synchronous io.Pipe()
	// guarantees readLoop has finished recording cancel(1) before we unblock chunk 2.
	h.send(codemodewire.FrameCancelCell, 1, "cancel-1", codemodewire.CancelCellPayload{})
	h.send(codemodewire.FrameCancelCell, 0, "cancel-barrier", codemodewire.CancelCellPayload{})

	var done codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameBlobChunk {
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done); err != nil {
				t.Fatalf("decode cell_done: %v", err)
			}
			break
		}
		t.Fatalf("unexpected frame %q while awaiting canceled cell_done", f.Type)
	}
	if done.OK {
		t.Fatalf("expected canceled cell_done OK=false, got OK=true snap_bytes=%d blobs=%v",
			len(done.WorkspaceSnapshot), done.BlobIDs)
	}
	if done.ErrorCode != codemodewire.ErrCodeInterrupted {
		t.Fatalf("ErrorCode = %q, want %q", done.ErrorCode, codemodewire.ErrCodeInterrupted)
	}
	if len(done.WorkspaceSnapshot) != 0 || len(done.BlobIDs) != 0 {
		t.Fatalf("canceled cell published checkpoint: snap_bytes=%d blobs=%v",
			len(done.WorkspaceSnapshot), done.BlobIDs)
	}
	// Worker stays healthy for subsequent cells and rolled back the canceled binding.
	h.send(codemodewire.FrameEvalCell, 2, "cell", codemodewire.EvalCellPayload{Code: `return typeof big;`})
	blobs := make(map[string]struct {
		kind string
		data []byte
	})
	bufs := make(map[string]*bytes.Buffer)
	kinds := make(map[string]string)
	var done2 codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		switch f.Type {
		case codemodewire.FrameBlobChunk:
			var ch codemodewire.BlobChunkPayload
			if err := codemodewire.DecodePayload(f, &ch); err != nil {
				t.Fatalf("decode blob_chunk: %v", err)
			}
			raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
			if err != nil {
				t.Fatalf("base64 decode blob_chunk: %v", err)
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
			if f.CellGen != 2 {
				h.t.Fatalf("cell_done cell_gen = %d, want %d", f.CellGen, 2)
			}
			if err := codemodewire.DecodePayload(f, &done2); err != nil {
				h.t.Fatalf("decode cell_done: %v", err)
			}
			goto cellDone
		default:
			h.t.Fatalf("unexpected frame %q during simple eval", f.Type)
		}
	}
cellDone:
	_ = blobs
	if !done2.OK || string(done2.Result) != `"undefined"` {
		t.Fatalf("post-cancel cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
	}
}
