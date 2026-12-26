package codeworker_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_RetainedResolverFromUnsettledCellDoesNotSettleNextCell checks that
// resolving the previous cell's unsettled promise from the next cell neither
// settles nor hijacks the current cell's own host call.
func TestWorker_RetainedResolverFromUnsettledCellDoesNotSettleNextCell(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-retained-res", 1)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell", codemodewire.EvalCellPayload{Code: `
		let resolve1;
		const p1 = new Promise((r) => { resolve1 = r; });
		return await p1;
	`})
	blobs := make(map[string]struct {
		kind string
		data []byte
	})
	bufs := make(map[string]*bytes.Buffer)
	kinds := make(map[string]string)
	var done1 codemodewire.CellDonePayload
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
			if f.CellGen != 1 {
				h.t.Fatalf("cell_done cell_gen = %d, want %d", f.CellGen, 1)
			}
			if err := codemodewire.DecodePayload(f, &done1); err != nil {
				h.t.Fatalf("decode cell_done: %v", err)
			}
			goto cellDone
		default:
			h.t.Fatalf("unexpected frame %q during simple eval", f.Type)
		}
	}
cellDone:
	_ = blobs
	if done1.OK || done1.ErrorCode != codemodewire.ErrCodeUnsettledPromise {
		t.Fatalf("cell 1 = ok:%v code:%q, want unsettled_promise", done1.OK, done1.ErrorCode)
	}

	// Cell 2 invokes cell 1's retained resolver, then performs its own host call.
	h.send(codemodewire.FrameEvalCell, 2, "c2-retained", codemodewire.EvalCellPayload{
		Code: `
			resolve1("stale-from-cell-1");
			const r = await globalThis.__hostCall("tool", JSON.stringify({ name: "ping", args: {} }));
			return { fromHost: r };
		`,
	})
	var sawHostCall bool
	var done2 codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameHostCall {
			sawHostCall = true
			h.send(codemodewire.FrameHostResponse, 2, f.ReqID, codemodewire.HostResponsePayload{
				OK:     true,
				Result: json.RawMessage(`"cell-2-pong"`),
			})
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done2); err != nil {
				t.Fatalf("decode done2: %v", err)
			}
			break
		}
	}
	if !sawHostCall || !done2.OK || !strings.Contains(string(done2.Result), "cell-2-pong") {
		t.Fatalf("cell 2 = sawHostCall:%v ok:%v result:%s err:%q, want cell-2-pong", sawHostCall, done2.OK, string(done2.Result), done2.Error)
	}
}

// TestWorker_ReturnPromiseControlFlowCompilesAndSettles checks that returning
// a promise from switch, labeled for-await, try/catch/finally, finally, and
// trailing-comment async generator statements compiles and settles.
func TestWorker_ReturnPromiseControlFlowCompilesAndSettles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "switch case return promise",
			src:  `switch (1) { case 1: return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "labeled for-await return promise",
			src:  `outer: for await (const x of [1]) { return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "try catch finally return promise",
			src:  `try { throw new Error("x"); } catch { return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "finally return promise",
			src:  `try { const a = 1; } finally { return Promise.resolve().then(() => globalThis.__hostCall("tool", "{}")); }`,
			want: `"ok"`,
		},
		{
			name: "trailing line comment after const and hoisted async generator",
			src: strings.Join([]string{
				`const first = await af() // trailing comment`,
				`let second = 0 // another comment`,
				`for await (const v of ag()) { second += v; }`,
				`return first + second // return comment`,
				`async function af() { return 10; }`,
				`async function* ag() { yield 20; yield 12; }`,
			}, "\n"),
			want: `42`,
		},
	}
	for i, tc := range cases {
		h := startWorker(t, "build-cf-"+tc.name, uint64(i+1))
		h.initOK(nil, nil)
		h.send(codemodewire.FrameEvalCell, uint64(i+1), tc.name, codemodewire.EvalCellPayload{Code: tc.src})
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				h.send(codemodewire.FrameHostResponse, uint64(i+1), f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: json.RawMessage(`"ok"`),
				})
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("%s: decode done: %v", tc.name, err)
				}
				break
			}
		}
		if !done.OK || string(done.Result) != tc.want {
			t.Fatalf("%s: got ok:%v result:%s err:%q, want %s", tc.name, done.OK, string(done.Result), done.Error, tc.want)
		}
	}
}
