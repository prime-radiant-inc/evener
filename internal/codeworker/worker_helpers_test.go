package codeworker_test

import (
	"bytes"
	"encoding/base64"

	"primeradiant.com/evener/agent/codemodewire"
)

// testBlob is the spilled blob shape shared by init handshakes and cell pumps.
// It is a type alias so existing map[string]struct{kind string; data []byte}
// values remain assignable.
type testBlob = struct {
	kind string
	data []byte
}

type pumpCellOptions struct {
	reqID string
	// reply answers each host_call frame. Returning false records the call
	// without sending a response so the test can reply later or directly.
	// A nil reply fails the test on any host_call.
	reply func(idx int, frame codemodewire.Frame, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool)
	// stopAfterHostCalls returns immediately after that many host_call frames
	// have been observed and handed to reply, for tests whose worker exits
	// without a cell_done frame.
	stopAfterHostCalls int
	onHostCall         func(idx int, frame codemodewire.Frame, hc codemodewire.HostCallPayload)
	onBlobChunk        func(ch codemodewire.BlobChunkPayload, raw []byte)
	onOutput           func(out codemodewire.CellOutputPayload)
}

type pumpCellResult struct {
	done           codemodewire.CellDonePayload
	hostCalls      []codemodewire.HostCallPayload
	hostCallFrames []codemodewire.Frame
	outputs        []codemodewire.CellOutputPayload
	blobs          map[string]testBlob
	blobChunks     []codemodewire.BlobChunkPayload
	blobChunkBytes [][]byte
}

// pumpCell sends one eval_cell and drives frames until cell_done, answering
// host_call frames through opts.reply. It collects every host call, output,
// and spilled blob it sees.
func (h *testHarness) pumpCell(gen uint64, code string, opts pumpCellOptions) pumpCellResult {
	h.t.Helper()
	reqID := opts.reqID
	if reqID == "" {
		reqID = "cell"
	}
	h.send(codemodewire.FrameEvalCell, gen, reqID, codemodewire.EvalCellPayload{Code: code})
	res := pumpCellResult{blobs: make(map[string]testBlob)}
	bufs := make(map[string]*bytes.Buffer)
	kinds := make(map[string]string)
	for {
		f := h.readFrame()
		switch f.Type {
		case codemodewire.FrameHostCall:
			var hc codemodewire.HostCallPayload
			if err := codemodewire.DecodePayload(f, &hc); err != nil {
				h.t.Fatalf("decode host_call: %v", err)
			}
			idx := len(res.hostCalls)
			res.hostCalls = append(res.hostCalls, hc)
			res.hostCallFrames = append(res.hostCallFrames, f)
			if opts.onHostCall != nil {
				opts.onHostCall(idx, f, hc)
			}
			if opts.reply == nil {
				h.t.Fatalf("unexpected host_call %q during cell", hc.Method)
			}
			if resp, ok := opts.reply(idx, f, hc); ok {
				h.send(codemodewire.FrameHostResponse, gen, f.ReqID, resp)
			}
			if opts.stopAfterHostCalls > 0 && len(res.hostCalls) == opts.stopAfterHostCalls {
				return res
			}
		case codemodewire.FrameBlobChunk:
			var ch codemodewire.BlobChunkPayload
			if err := codemodewire.DecodePayload(f, &ch); err != nil {
				h.t.Fatalf("decode blob_chunk: %v", err)
			}
			raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
			if err != nil {
				h.t.Fatalf("base64 decode blob_chunk: %v", err)
			}
			res.blobChunks = append(res.blobChunks, ch)
			res.blobChunkBytes = append(res.blobChunkBytes, raw)
			if opts.onBlobChunk != nil {
				opts.onBlobChunk(ch, raw)
			}
			if bufs[ch.BlobID] == nil {
				bufs[ch.BlobID] = &bytes.Buffer{}
				kinds[ch.BlobID] = ch.Kind
			}
			bufs[ch.BlobID].Write(raw)
			if ch.EOF {
				res.blobs[ch.BlobID] = testBlob{kind: kinds[ch.BlobID], data: append([]byte(nil), bufs[ch.BlobID].Bytes()...)}
			}
		case codemodewire.FrameCellOutput:
			var out codemodewire.CellOutputPayload
			if err := codemodewire.DecodePayload(f, &out); err != nil {
				h.t.Fatalf("decode cell_output: %v", err)
			}
			res.outputs = append(res.outputs, out)
			if opts.onOutput != nil {
				opts.onOutput(out)
			}
		case codemodewire.FrameCellDone:
			if f.CellGen != gen {
				h.t.Fatalf("cell_done cell_gen = %d, want %d", f.CellGen, gen)
			}
			if err := codemodewire.DecodePayload(f, &res.done); err != nil {
				h.t.Fatalf("decode cell_done: %v", err)
			}
			return res
		default:
			h.t.Fatalf("unexpected frame %q during cell", f.Type)
		}
	}
}
