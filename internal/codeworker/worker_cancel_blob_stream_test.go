package codeworker_test

import (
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

	cancelSent := false
	res := h.pumpCell(1, `const big = new Uint8Array(400 * 1024); big[0] = 7; return "done";`, pumpCellOptions{
		reqID: "c-cancel-blob",
		onBlobChunk: func(ch codemodewire.BlobChunkPayload, _ []byte) {
			if cancelSent {
				return
			}
			if ch.EOF {
				t.Fatalf("expected multi-chunk spill, chunk 1 already EOF")
			}
			cancelSent = true
			// Deliver FrameCancelCell(1) while the worker is blocked writing chunk 2,
			// then send a second harmless FrameCancelCell(0) so the synchronous io.Pipe()
			// guarantees readLoop has finished recording cancel(1) before we unblock chunk 2.
			h.send(codemodewire.FrameCancelCell, 1, "cancel-1", codemodewire.CancelCellPayload{})
			h.send(codemodewire.FrameCancelCell, 0, "cancel-barrier", codemodewire.CancelCellPayload{})
		},
	})
	if len(res.blobChunks) == 0 {
		t.Fatal("expected at least one blob_chunk before cancel, got none")
	}
	if res.done.OK {
		t.Fatalf("expected canceled cell_done OK=false, got OK=true snap_bytes=%d blobs=%v",
			len(res.done.WorkspaceSnapshot), res.done.BlobIDs)
	}
	if res.done.ErrorCode != codemodewire.ErrCodeInterrupted {
		t.Fatalf("ErrorCode = %q, want %q", res.done.ErrorCode, codemodewire.ErrCodeInterrupted)
	}
	if len(res.done.WorkspaceSnapshot) != 0 || len(res.done.BlobIDs) != 0 {
		t.Fatalf("canceled cell published checkpoint: snap_bytes=%d blobs=%v",
			len(res.done.WorkspaceSnapshot), res.done.BlobIDs)
	}
	// Worker stays healthy for subsequent cells and rolled back the canceled binding.
	done2, _ := h.evalSimple(2, `return typeof big;`)
	if !done2.OK || string(done2.Result) != `"undefined"` {
		t.Fatalf("post-cancel cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
	}
}
