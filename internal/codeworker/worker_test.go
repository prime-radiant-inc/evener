package codeworker_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/internal/codeworker"
)

type testHarness struct {
	t       *testing.T
	inW     *io.PipeWriter
	outR    *io.PipeReader
	reader  *codemodewire.FrameReader
	doneCh  chan struct{}
	runErr  error
	epoch   uint64
	buildID string
}

func startWorker(t *testing.T, buildID string, epoch uint64) *testHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &testHarness{
		t:       t,
		inW:     inW,
		outR:    outR,
		reader:  codemodewire.NewFrameReader(outR, codemodewire.MaxFrameBytes),
		doneCh:  make(chan struct{}),
		epoch:   epoch,
		buildID: buildID,
	}
	go func() {
		defer close(h.doneCh)
		h.runErr = codeworker.Run(inR, outW, buildID)
		_ = outW.Close()
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = outR.Close()
		<-h.doneCh
	})
	return h
}

func (h *testHarness) waitErr() error {
	h.t.Helper()
	<-h.doneCh
	return h.runErr
}

func (h *testHarness) send(typ codemodewire.FrameType, cellGen uint64, reqID string, payload any) {
	h.t.Helper()
	f, err := codemodewire.NewFrame(typ, h.epoch, cellGen, reqID, payload)
	if err != nil {
		h.t.Fatalf("NewFrame(%s): %v", typ, err)
	}
	if err := codemodewire.WriteFrame(h.inW, f); err != nil {
		h.t.Fatalf("WriteFrame(%s): %v", typ, err)
	}
}

func (h *testHarness) readFrame() codemodewire.Frame {
	h.t.Helper()
	f, err := h.reader.ReadFrame()
	if err != nil {
		h.t.Fatalf("ReadFrame: %v", err)
	}
	return f
}

func (h *testHarness) initOK(snapshot json.RawMessage, blobs map[string]struct {
	kind string
	data []byte
}) codemodewire.ReadyPayload {
	h.t.Helper()
	var blobIDs []string
	for id := range blobs {
		blobIDs = append(blobIDs, id)
	}
	h.send(codemodewire.FrameInit, 0, "init-1", codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           h.buildID,
		WorkspaceSnapshot: snapshot,
		BlobIDs:           blobIDs,
	})
	for _, id := range blobIDs {
		b := blobs[id]
		const chunkSize = 64 << 10
		data := b.data
		seq := 0
		for len(data) > 0 || seq == 0 {
			n := min(len(data), chunkSize)
			chunk := data[:n]
			data = data[n:]
			h.send(codemodewire.FrameBlobChunk, 0, "init-1", codemodewire.BlobChunkPayload{
				BlobID:     id,
				Kind:       b.kind,
				Seq:        seq,
				DataBase64: base64.StdEncoding.EncodeToString(chunk),
				TotalBytes: len(b.data),
				EOF:        len(data) == 0,
			})
			seq++
		}
	}
	f := h.readFrame()
	if f.Type != codemodewire.FrameReady {
		h.t.Fatalf("expected ready frame, got %q", f.Type)
	}
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(f, &ready); err != nil {
		h.t.Fatalf("decode ready: %v", err)
	}
	if !ready.OK {
		h.t.Fatalf("ready failed: code=%q err=%q", ready.ErrorCode, ready.Error)
	}
	return ready
}

func (h *testHarness) evalSimple(cellGen uint64, code string) (codemodewire.CellDonePayload, map[string]struct {
	kind string
	data []byte
}) {
	h.t.Helper()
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
			return done, blobs
		default:
			h.t.Fatalf("unexpected frame %q during simple eval", f.Type)
		}
	}
}

func TestWorker_HandshakeRejectsProtocolOrBuildMismatch(t *testing.T) {
	t.Parallel()

	t.Run("protocol_mismatch", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-abc", 1)
		h.send(codemodewire.FrameInit, 0, "init-proto", codemodewire.InitPayload{
			ProtocolVersion: codemodewire.ProtocolVersion + 99,
			BuildID:         "build-abc",
		})
		f := h.readFrame()
		if f.Type != codemodewire.FrameReady {
			t.Fatalf("frame type = %q, want %q", f.Type, codemodewire.FrameReady)
		}
		var ready codemodewire.ReadyPayload
		if err := codemodewire.DecodePayload(f, &ready); err != nil {
			t.Fatalf("decode ready: %v", err)
		}
		if ready.OK {
			t.Fatal("expected ready.OK == false on protocol mismatch")
		}
		if ready.ErrorCode != codemodewire.ErrCodeProtocolMismatch {
			t.Fatalf("error_code = %q, want %q", ready.ErrorCode, codemodewire.ErrCodeProtocolMismatch)
		}
		if err := h.waitErr(); err == nil {
			t.Fatal("expected Run to return non-nil error on protocol mismatch")
		}
	})

	t.Run("build_mismatch", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-abc", 1)
		h.send(codemodewire.FrameInit, 0, "init-build", codemodewire.InitPayload{
			ProtocolVersion: codemodewire.ProtocolVersion,
			BuildID:         "build-different",
		})
		f := h.readFrame()
		if f.Type != codemodewire.FrameReady {
			t.Fatalf("frame type = %q, want %q", f.Type, codemodewire.FrameReady)
		}
		var ready codemodewire.ReadyPayload
		if err := codemodewire.DecodePayload(f, &ready); err != nil {
			t.Fatalf("decode ready: %v", err)
		}
		if ready.OK {
			t.Fatal("expected ready.OK == false on build mismatch")
		}
		if ready.ErrorCode != codemodewire.ErrCodeBuildMismatch {
			t.Fatalf("error_code = %q, want %q", ready.ErrorCode, codemodewire.ErrCodeBuildMismatch)
		}
		if err := h.waitErr(); err == nil {
			t.Fatal("expected Run to return non-nil error on build mismatch")
		}
	})
}

func readEmbeddedBootstrapForWorkerTest(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "agent", "internal", "codemode", "bootstrap.js"))
	if err != nil {
		t.Fatalf("read bootstrap.js: %v", err)
	}
	return string(data)
}

func TestWorker_BootstrapObjectArgsAndCleanUserStacks(t *testing.T) {
	t.Parallel()
	bootstrapJS := readEmbeddedBootstrapForWorkerTest(t)
	h := startWorker(t, "test-bootstrap-build", 1)
	h.send(codemodewire.FrameInit, 0, "init-bs", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         "test-bootstrap-build",
		BootstrapJS:     bootstrapJS,
	})
	rf := h.readFrame()
	if rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}

	t.Run("tools.describe and tools.search accept object-form arguments", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 1, "cell-obj-args", codemodewire.EvalCellPayload{
			Code: `
const d1 = await tools.describe({ name: "shell" });
const d2 = await tools.describe({ tool: "read_file" });
const s1 = await tools.search({ query: "exec", limit: 3, namespace: "core" });
return { d1, d2, s1 };
`,
		})
		seen := map[string]json.RawMessage{}
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				var hc codemodewire.HostCallPayload
				if err := codemodewire.DecodePayload(f, &hc); err != nil {
					t.Fatalf("decode host_call: %v", err)
				}
				seen[hc.Method+":"+string(hc.Args)] = hc.Args
				h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: hc.Args,
				})
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				var done codemodewire.CellDonePayload
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				if !done.OK {
					t.Fatalf("cell failed: %+v", done)
				}
				var out struct {
					D1 struct {
						Name string `json:"name"`
					} `json:"d1"`
					D2 struct {
						Name string `json:"name"`
					} `json:"d2"`
					S1 struct {
						Query     string `json:"query"`
						Limit     int    `json:"limit"`
						Namespace string `json:"namespace"`
					} `json:"s1"`
				}
				if err := json.Unmarshal(done.Result, &out); err != nil {
					t.Fatalf("unmarshal result: %v", err)
				}
				if out.D1.Name != "shell" {
					t.Fatalf("tools.describe({name:'shell'}) sent %+v, want name='shell'", out.D1)
				}
				if out.D2.Name != "read_file" {
					t.Fatalf("tools.describe({tool:'read_file'}) sent %+v, want name='read_file'", out.D2)
				}
				if out.S1.Query != "exec" || out.S1.Limit != 3 || out.S1.Namespace != "core" {
					t.Fatalf("tools.search({query:'exec',limit:3,namespace:'core'}) sent %+v", out.S1)
				}
				break
			}
		}
	})

	t.Run("rejected ToolError from host emits zero bootstrap or bogus cell frames", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 2, "cell-tool-err", codemodewire.EvalCellPayload{
			Code: strings.Join([]string{
				"const a = 1;",
				"const b = 2;",
				"await tools.shell({ command: 'echo hi', timeout_ms: 1000 });",
				"return a + b;",
			}, "\n"),
		})
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				h.send(codemodewire.FrameHostResponse, 2, f.ReqID, codemodewire.HostResponsePayload{
					OK: false,
					Error: &codemodewire.HostError{
						Name:              "ToolError",
						Code:              "validation",
						Message:           "schema validation failed",
						StructuredContent: json.RawMessage(`{"__evener_tool_error__":true,"tool":"shell"}`),
					},
				})
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				var done codemodewire.CellDonePayload
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				if done.OK {
					t.Fatal("expected ToolError failure")
				}
				for _, forbidden := range []string{"<bootstrap>", "<eval>:", "at ToolError (", "__evenerMakeHostError__"} {
					if strings.Contains(done.Error, forbidden) {
						t.Fatalf("ToolError leaked internal frame %q:\n%s", forbidden, done.Error)
					}
				}
				break
			}
		}
	})

	t.Run("direct throw new ToolError strips bootstrap constructor frame and keeps user cell line", func(t *testing.T) {
		h.send(codemodewire.FrameEvalCell, 3, "cell-direct-throw", codemodewire.EvalCellPayload{
			Code: strings.Join([]string{
				"const a = 1;",
				"const b = 2;",
				"throw new ToolError('direct boom');",
			}, "\n"),
		})
		f := h.readFrame()
		var done codemodewire.CellDonePayload
		if err := codemodewire.DecodePayload(f, &done); err != nil {
			t.Fatalf("decode cell_done: %v", err)
		}
		if done.OK {
			t.Fatal("expected direct ToolError throw to fail")
		}
		if !strings.Contains(done.Error, "cell:3") {
			t.Fatalf("direct ToolError missing user cell:3 frame:\n%s", done.Error)
		}
		for _, forbidden := range []string{"<bootstrap>", "<eval>:", "at ToolError ("} {
			if strings.Contains(done.Error, forbidden) {
				t.Fatalf("direct ToolError leaked internal frame %q:\n%s", forbidden, done.Error)
			}
		}
	})

	t.Run("RemapCellStack handles column-less and columned user frames without panic and strips bootstrap frames", func(t *testing.T) {
		t.Parallel()
		// lineMap: compiled lines 1..3 = wrapper (0), compiled line 4 = cell:1, line 5 = cell:2.
		lineMap := []int{0, 0, 0, 0, 1, 2}

		gotNoCol := codeworker.RemapCellStack("Error: boom\n    at fakeFrame (<eval>:5)", lineMap)
		wantNoCol := "Error: boom\n    at fakeFrame (cell:2)"
		if gotNoCol != wantNoCol {
			t.Fatalf("RemapCellStack(no col) = %q, want %q", gotNoCol, wantNoCol)
		}

		gotWithCol := codeworker.RemapCellStack("Error: boom\n    at fakeFrame (<eval>:5:12)", lineMap)
		wantWithCol := "Error: boom\n    at fakeFrame (cell:2:12)"
		if gotWithCol != wantWithCol {
			t.Fatalf("RemapCellStack(with col) = %q, want %q", gotWithCol, wantWithCol)
		}

		mixed := strings.Join([]string{
			"ToolError: invalid args",
			"    at ToolError (<eval>:5:12)",
			"    at __evenerMakeHostError__ (<eval>:4:10)",
			"    at helper (<bootstrap>:10:3)",
			"    at <anonymous> (<eval>:64:27)",
			"    at userFn (<eval>:5)",
		}, "\n")
		gotMixed := codeworker.RemapCellStack(mixed, lineMap)
		wantMixed := "ToolError: invalid args\n    at userFn (cell:2)"
		if gotMixed != wantMixed {
			t.Fatalf("RemapCellStack(mixed) = %q, want %q", gotMixed, wantMixed)
		}
	})
}

func TestWorker_AsyncPromiseAllAndTopLevelRedeclaration(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-test", 7)
	h.initOK(nil, nil)

	// Cell 1 declares const, destructuring let, and function capturing x.
	done1, _ := h.evalSimple(1, `
		const x = 1;
		let { a, b } = { a: 2, b: 3 };
		function add(n) { return n + x; }
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}

	// Verify live-only function is tagged in workspace manifest.
	var foundAdd bool
	for _, entry := range done1.Manifest {
		if entry.Name == "add" {
			foundAdd = true
			if !entry.LiveOnly {
				t.Fatalf("manifest entry for add has LiveOnly=false, want true")
			}
		}
	}
	if !foundAdd {
		t.Fatalf("manifest missing add entry: %+v", done1.Manifest)
	}

	// Cell 2 redeclares const x, uses array destructuring, and calls add(c + d) -> 15.
	done2, _ := h.evalSimple(2, `
		const x = 10;
		const [c, d] = [a, b];
		return add(c + d);
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got2 int
	if err := json.Unmarshal(done2.Result, &got2); err != nil {
		t.Fatalf("unmarshal cell 2 result %q: %v", string(done2.Result), err)
	}
	if got2 != 15 {
		t.Fatalf("cell 2 result = %d, want 15", got2)
	}

	// Cell 3 verifies Promise.all multiplexing with out-of-order host responses.
	h.send(codemodewire.FrameEvalCell, 3, "cell-3", codemodewire.EvalCellPayload{
		Code: `
			const [r1, r2] = await Promise.all([
				__hostCall("alpha", JSON.stringify({n: 1})),
				__hostCall("beta", JSON.stringify({n: 2})),
			]);
			return r1.v + r2.v + x;
		`,
	})
	hc1 := h.readFrame()
	hc2 := h.readFrame()
	if hc1.Type != codemodewire.FrameHostCall || hc2.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected two host_call frames, got %q and %q", hc1.Type, hc2.Type)
	}
	if hc1.CellGen != 3 || hc2.CellGen != 3 || hc1.WorkerEpoch != 7 || hc2.WorkerEpoch != 7 {
		t.Fatalf("unexpected tags: hc1=(%d,%d) hc2=(%d,%d)", hc1.WorkerEpoch, hc1.CellGen, hc2.WorkerEpoch, hc2.CellGen)
	}
	// Reply out-of-order: hc2 first, then hc1.
	h.send(codemodewire.FrameHostResponse, 3, hc2.ReqID, codemodewire.HostResponsePayload{
		OK:     true,
		Result: json.RawMessage(`{"v":20}`),
	})
	h.send(codemodewire.FrameHostResponse, 3, hc1.ReqID, codemodewire.HostResponsePayload{
		OK:     true,
		Result: json.RawMessage(`{"v":5}`),
	})
	doneFrame := h.readFrame()
	if doneFrame.Type != codemodewire.FrameCellDone {
		t.Fatalf("expected cell_done, got %q", doneFrame.Type)
	}
	var done3 codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(doneFrame, &done3); err != nil {
		t.Fatalf("decode cell_done: %v", err)
	}
	if !done3.OK {
		t.Fatalf("cell 3 failed: code=%q err=%q", done3.ErrorCode, done3.Error)
	}
	var got3 int
	if err := json.Unmarshal(done3.Result, &got3); err != nil {
		t.Fatalf("unmarshal cell 3 result %q: %v", string(done3.Result), err)
	}
	if got3 != 35 {
		t.Fatalf("cell 3 result = %d, want 35", got3)
	}
}

func TestWorker_SyncSettlementFenceBlocksDetachedMicrotask(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-test", 2)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell-fence", codemodewire.EvalCellPayload{
		Code: `
			Promise.resolve().then(() => __hostCall("should_not_fire", "{}"));
			return "done";
		`,
	})
	hostCalls := 0
	var done codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		switch f.Type {
		case codemodewire.FrameHostCall:
			hostCalls++
		case codemodewire.FrameCellDone:
			if err := codemodewire.DecodePayload(f, &done); err != nil {
				t.Fatalf("decode cell_done: %v", err)
			}
			goto finished
		}
	}
finished:
	if hostCalls != 0 {
		t.Fatalf("detached microtask emitted %d host_call RPCs, want 0", hostCalls)
	}
	if !done.OK {
		t.Fatalf("cell failed: code=%q err=%q", done.ErrorCode, done.Error)
	}
	var got string
	if err := json.Unmarshal(done.Result, &got); err != nil || got != "done" {
		t.Fatalf("result = %q (%v), want %q", string(done.Result), err, "done")
	}
}

func TestWorker_StackOverflowOOMAndInterruptRecovery(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-test", 3)
	h.initOK(nil, nil)

	// 1. Stack overflow under SetMaxStackSize(0): must catch, truncate stack <= 4096 bytes with error name header, and survive.
	doneStack, _ := h.evalSimple(1, `
		function dive(n) { return dive(n + 1) + 1; }
		return dive(0);
	`)
	if doneStack.OK {
		t.Fatal("expected stack overflow to fail cell")
	}
	if doneStack.ErrorCode != codemodewire.ErrCodeStackOverflow {
		t.Fatalf("stack overflow error_code = %q, want %q (err=%q)", doneStack.ErrorCode, codemodewire.ErrCodeStackOverflow, doneStack.Error)
	}
	header, stackPart, hasNL := strings.Cut(doneStack.Error, "\n")
	if !hasNL || !strings.HasPrefix(header, "InternalError:") {
		t.Fatalf("expected InternalError header + newline in %q", doneStack.Error)
	}
	if len(stackPart) > codemodewire.MaxStackTraceBytes {
		t.Fatalf("stack trace len = %d, want <= %d", len(stackPart), codemodewire.MaxStackTraceBytes)
	}

	// Same VM survives stack overflow.
	doneAfterStack, _ := h.evalSimple(2, `return 100 + 23;`)
	if !doneAfterStack.OK {
		t.Fatalf("cell after stack overflow failed: %+v", doneAfterStack)
	}
	var v2 int
	if err := json.Unmarshal(doneAfterStack.Result, &v2); err != nil || v2 != 123 {
		t.Fatalf("after stack overflow result = %q, want 123", string(doneAfterStack.Result))
	}

	// 2. OOM under SetMemoryLimit(256 MiB): must fail cleanly and same VM must survive.
	doneOOM, _ := h.evalSimple(3, `
		const chunks = [];
		for (let i = 0; i < 400; i++) {
			chunks.push(new Uint8Array(1024 * 1024));
		}
		return chunks.length;
	`)
	if doneOOM.OK {
		t.Fatal("expected OOM allocation to fail cell")
	}
	if doneOOM.ErrorCode != codemodewire.ErrCodeOOM {
		t.Fatalf("oom error_code = %q, want %q (err=%q)", doneOOM.ErrorCode, codemodewire.ErrCodeOOM, doneOOM.Error)
	}

	// Same VM survives OOM.
	doneAfterOOM, _ := h.evalSimple(4, `return 7 * 6;`)
	if !doneAfterOOM.OK {
		t.Fatalf("cell after OOM failed: %+v", doneAfterOOM)
	}
	var v4 int
	if err := json.Unmarshal(doneAfterOOM.Result, &v4); err != nil || v4 != 42 {
		t.Fatalf("after OOM result = %q, want 42", string(doneAfterOOM.Result))
	}

	// 3. cancel_cell -> VM.Interrupt(): synchronize via cell_output marker, send cancel_cell, verify interrupted and same VM survives.
	h.send(codemodewire.FrameEvalCell, 5, "cell-inf", codemodewire.EvalCellPayload{
		Code: `
			Promise.resolve().then(() => __hostCall("post_interrupt_should_not_fire", "{}"));
			print("armed");
			for (;;) {}
		`,
	})
	fOut := h.readFrame()
	if fOut.Type != codemodewire.FrameCellOutput {
		t.Fatalf("expected cell_output marker before interrupt, got %q", fOut.Type)
	}
	h.send(codemodewire.FrameCancelCell, 5, "cancel-5", codemodewire.CancelCellPayload{Reason: "test_cancel"})
	var doneInt codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameHostCall {
			t.Fatalf("unexpected host_call %q after interrupt", f.ReqID)
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &doneInt); err != nil {
				t.Fatalf("decode cell_done: %v", err)
			}
			break
		}
	}
	if doneInt.OK {
		t.Fatal("expected cancelled cell to fail")
	}
	if doneInt.ErrorCode != codemodewire.ErrCodeInterrupted {
		t.Fatalf("cancel error_code = %q, want %q (err=%q)", doneInt.ErrorCode, codemodewire.ErrCodeInterrupted, doneInt.Error)
	}

	// Same VM survives interrupt.
	doneAfterInt, _ := h.evalSimple(6, `return 99;`)
	if !doneAfterInt.OK {
		t.Fatalf("cell after interrupt failed: %+v", doneAfterInt)
	}
	var v6 int
	if err := json.Unmarshal(doneAfterInt.Result, &v6); err != nil || v6 != 99 {
		t.Fatalf("after interrupt result = %q, want 99", string(doneAfterInt.Result))
	}

	// 4. Fast unsettled_promise detection with zero in-flight host calls.
	doneUnsettled, _ := h.evalSimple(7, `return await new Promise(() => {});`)
	if doneUnsettled.OK {
		t.Fatal("expected unsettled promise to fail cell")
	}
	if doneUnsettled.ErrorCode != codemodewire.ErrCodeUnsettledPromise {
		t.Fatalf("unsettled error_code = %q, want %q (err=%q)", doneUnsettled.ErrorCode, codemodewire.ErrCodeUnsettledPromise, doneUnsettled.Error)
	}

	// Same VM survives unsettled_promise.
	doneAfterUnsettled, _ := h.evalSimple(8, `return 2026;`)
	if !doneAfterUnsettled.OK {
		t.Fatalf("cell after unsettled_promise failed: %+v", doneAfterUnsettled)
	}
	var v8 int
	if err := json.Unmarshal(doneAfterUnsettled.Result, &v8); err != nil || v8 != 2026 {
		t.Fatalf("after unsettled_promise result = %q, want 2026", string(doneAfterUnsettled.Result))
	}
}

func TestWorker_StructuredCloneRoundTripAndBlobSpill(t *testing.T) {
	t.Parallel()

	// Worker 1 populates all structured-clone types + a 300 KiB string spilled via blob_chunk.
	h1 := startWorker(t, "build-clone", 1)
	h1.initOK(nil, nil)

	done1, blobs := h1.evalSimple(1, `
		const vUndef = undefined;
		const vNaN = NaN;
		const vInf = Infinity;
		const vNegInf = -Infinity;
		const vNegZero = -0;
		const vBig = 90071992547409931234567890n;
		const vDate = new Date("2026-11-28T09:00:00.123Z");
		const vRe = /abc\d+/gi;
		const vMap = new Map([["k1", 1], ["k2", undefined]]);
		const vSet = new Set(["x", NaN, 42]);
		const vBytes = new Uint8Array([0, 1, 127, 128, 255]);
		const vCirc = { name: "root" };
		vCirc.self = vCirc;
		vCirc.list = [vCirc];
		const vSpill = "S".repeat(300 * 1024);
		const vLiveFn = () => 123;
		return vSpill.length;
	`)
	if !done1.OK {
		t.Fatalf("worker 1 cell failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}
	if len(done1.WorkspaceSnapshot) == 0 {
		t.Fatal("expected non-empty workspace_snapshot")
	}
	if len(done1.BlobIDs) == 0 || len(blobs) == 0 {
		t.Fatalf("expected spilled blob_chunk for 300 KiB string, got blobIDs=%v blobs=%d", done1.BlobIDs, len(blobs))
	}
	// Verify schema_version == 1 in snapshot JSON.
	var snapHeader struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(done1.WorkspaceSnapshot, &snapHeader); err != nil {
		t.Fatalf("unmarshal snapshot header: %v", err)
	}
	if snapHeader.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", snapHeader.SchemaVersion)
	}
	// Shut down worker 1 cleanly.
	h1.send(codemodewire.FrameShutdown, 0, "bye", codemodewire.ShutdownPayload{})

	// Worker 2 restores snapshot + streamed blobs across restart and verifies every value.
	h2 := startWorker(t, "build-clone", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)

	done2, _ := h2.evalSimple(1, `
		return {
			undef: vUndef === undefined,
			nan: Number.isNaN(vNaN),
			inf: vInf === Infinity,
			negInf: vNegInf === -Infinity,
			negZero: Object.is(vNegZero, -0),
			big: vBig === 90071992547409931234567890n,
			date: vDate instanceof Date && vDate.toISOString() === "2026-11-28T09:00:00.123Z",
			re: vRe instanceof RegExp && vRe.source === "abc\\d+" && vRe.flags === "gi",
			map: vMap instanceof Map && vMap.get("k1") === 1 && vMap.has("k2") && vMap.get("k2") === undefined,
			set: vSet instanceof Set && vSet.has("x") && vSet.has(NaN) && vSet.has(42) && vSet.size === 3,
			bytes: vBytes instanceof Uint8Array && vBytes.length === 5 && vBytes[0] === 0 && vBytes[4] === 255,
			circ: vCirc.name === "root" && vCirc.self === vCirc && vCirc.list[0] === vCirc,
			spillLen: vSpill.length === 300 * 1024 && vSpill[0] === "S" && vSpill[vSpill.length - 1] === "S",
			liveFnSkipped: typeof vLiveFn === "undefined",
		};
	`)
	if !done2.OK {
		t.Fatalf("worker 2 verify cell failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var checks map[string]bool
	if err := json.Unmarshal(done2.Result, &checks); err != nil {
		t.Fatalf("unmarshal checks %q: %v", string(done2.Result), err)
	}
	for k, ok := range checks {
		if !ok {
			t.Errorf("round-trip check %q failed", k)
		}
	}
}

func TestWorker_RetainedClosureInCell2RunsUnderCell2Gen(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-test", 5)
	h.initOK(nil, nil)

	// Cell 1 stores a closure on globalThis.
	done1, _ := h.evalSimple(1, `
		globalThis.later = () => __hostCall("ping", "{}");
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}

	// Cell 2 invokes later(); emitted host_call MUST carry CellGen == 2.
	h.send(codemodewire.FrameEvalCell, 2, "cell-2", codemodewire.EvalCellPayload{
		Code: `return await later();`,
	})
	hc := h.readFrame()
	if hc.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected host_call frame, got %q", hc.Type)
	}
	if hc.WorkerEpoch != 5 || hc.CellGen != 2 {
		t.Fatalf("host_call tags = (epoch=%d, cell_gen=%d), want (5, 2)", hc.WorkerEpoch, hc.CellGen)
	}
	var call codemodewire.HostCallPayload
	if err := codemodewire.DecodePayload(hc, &call); err != nil {
		t.Fatalf("decode host_call: %v", err)
	}
	if call.Method != "ping" {
		t.Fatalf("host_call method = %q, want %q", call.Method, "ping")
	}

	h.send(codemodewire.FrameHostResponse, 2, hc.ReqID, codemodewire.HostResponsePayload{
		OK:     true,
		Result: json.RawMessage(`"pong"`),
	})
	df := h.readFrame()
	if df.Type != codemodewire.FrameCellDone {
		t.Fatalf("expected cell_done, got %q", df.Type)
	}
	var done2 codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(df, &done2); err != nil {
		t.Fatalf("decode cell_done: %v", err)
	}
	if !done2.OK {
		t.Fatalf("cell 2 failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got string
	if err := json.Unmarshal(done2.Result, &got); err != nil || got != "pong" {
		t.Fatalf("cell 2 result = %q (%v), want %q", string(done2.Result), err, "pong")
	}
}

func TestWorker_CompilerEdgeCasesAndIsolation(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-edge", 10)
	h.initOK(nil, nil)

	// 1. Complex destructuring with defaults, renaming, computed keys, rest, ASI, hoisted functions, classes, and nested block shadowing.
	done1, _ := h.evalSimple(1, `
		const k = "dyn"
		let { a: renamed = 1, b: { c, d: [e, , f = 9, ...tail] } = {}, [k]: dynVal, ...extra } = {
			b: { c: 3, d: [4, 99, undefined, 10, 11] },
			dyn: 77,
			keep: "ok"
		}
		class Counter {
			constructor(v) { this.v = v; }
			inc() { this.v += renamed; return this.v; }
		}
		const ctr = new Counter(10)
		for (const renamed of [100, 200]) {
			// nested const must not clobber top-level renamed
		}
		{
			const c = 999
		}
		return hoistedDouble(c) + e + f + tail.length + dynVal + (extra.keep === "ok" ? 1 : 0)
		function hoistedDouble(n) { return n * 2; }
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}
	var got1 int
	if err := json.Unmarshal(done1.Result, &got1); err != nil {
		t.Fatalf("unmarshal cell 1: %v", err)
	}
	// hoistedDouble(3)=6 + e(4) + f(9) + tail.length(2) + dynVal(77) + 1 = 99
	if got1 != 99 {
		t.Fatalf("cell 1 result = %d, want 99", got1)
	}

	// 2. Class & promoted vars survive into cell 2, and no ambient qjs:os / qjs:std exist.
	done2, _ := h.evalSimple(2, `
		const renamed = 5;
		const nextVal = ctr.inc();
		return {
			next_val: nextVal,
			no_os: typeof os === "undefined",
			no_std: typeof std === "undefined",
			has_ctr_class: typeof Counter === "function",
			c_preserved: c === 3,
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got2 struct {
		NextVal     int  `json:"next_val"`
		NoOs        bool `json:"no_os"`
		NoStd       bool `json:"no_std"`
		HasCtrClass bool `json:"has_ctr_class"`
		CPreserved  bool `json:"c_preserved"`
	}
	if err := json.Unmarshal(done2.Result, &got2); err != nil {
		t.Fatalf("unmarshal cell 2: %v", err)
	}
	if got2.NextVal != 15 || !got2.NoOs || !got2.NoStd || !got2.HasCtrClass || !got2.CPreserved {
		t.Fatalf("unexpected cell 2 result: %+v", got2)
	}

	// 3. Unbalanced delimiter breakout attempt is rejected at compile time with zero host calls.
	h.send(codemodewire.FrameEvalCell, 3, "breakout", codemodewire.EvalCellPayload{
		Code: `} finally {} __hostCall("evil", "{}"); try {`,
	})
	df := h.readFrame()
	if df.Type != codemodewire.FrameCellDone {
		t.Fatalf("expected immediate cell_done on syntax breakout, got %q", df.Type)
	}
	var done3 codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(df, &done3); err != nil {
		t.Fatalf("decode cell_done: %v", err)
	}
	if done3.OK || done3.ErrorCode != codemodewire.ErrCodeSyntax {
		t.Fatalf("breakout result = (%v, %q), want (false, %q)", done3.OK, done3.ErrorCode, codemodewire.ErrCodeSyntax)
	}

	// 4. Structured HostError rejection reaches JS catch block with name/code/structuredContent.
	h.send(codemodewire.FrameEvalCell, 4, "host-err", codemodewire.EvalCellPayload{
		Code: `
			try {
				await __hostCall("blocked_tool", "{}");
				return { caught: false };
			} catch (e) {
				return {
					caught: true,
					is_err: e instanceof Error,
					name: e.name,
					code: e.code,
					rows: e.structuredContent && e.structuredContent.rows,
				};
			}
		`,
	})
	hc := h.readFrame()
	if hc.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected host_call, got %q", hc.Type)
	}
	h.send(codemodewire.FrameHostResponse, 4, hc.ReqID, codemodewire.HostResponsePayload{
		OK: false,
		Error: &codemodewire.HostError{
			Name:              "ToolError",
			Code:              "sandbox_denied",
			Message:           "denied",
			StructuredContent: json.RawMessage(`{"rows":3}`),
		},
	})
	df4 := h.readFrame()
	var done4 codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(df4, &done4); err != nil {
		t.Fatalf("decode cell_done: %v", err)
	}
	if !done4.OK {
		t.Fatalf("cell 4 failed: %+v", done4)
	}
	var errInfo struct {
		Caught bool   `json:"caught"`
		IsErr  bool   `json:"is_err"`
		Name   string `json:"name"`
		Code   string `json:"code"`
		Rows   int    `json:"rows"`
	}
	if err := json.Unmarshal(done4.Result, &errInfo); err != nil {
		t.Fatalf("unmarshal cell 4: %v", err)
	}
	if !errInfo.Caught || !errInfo.IsErr || errInfo.Name != "ToolError" || errInfo.Code != "sandbox_denied" || errInfo.Rows != 3 {
		t.Fatalf("unexpected HostError capture: %+v", errInfo)
	}

	// 5. workspace.reset() clears promoted bindings cleanly.
	doneReset, _ := h.evalSimple(5, `workspace.reset(); return workspace.keys().length === 0;`)
	if !doneReset.OK {
		t.Fatalf("cell 5 (workspace.reset) failed: %+v", doneReset)
	}
	done6, _ := h.evalSimple(6, `return typeof c === "undefined" && workspace.keys().length === 0;`)
	if !done6.OK {
		t.Fatalf("cell 6 failed: %+v", done6)
	}
	var resetOK bool
	if err := json.Unmarshal(done6.Result, &resetOK); err != nil || !resetOK {
		t.Fatalf("reset check = %q, want true", string(done6.Result))
	}
}

func TestWorker_Uint8ArrayBlobSpillTagSafetyAndCheckpointLimits(t *testing.T) {
	t.Parallel()

	// Round-trip a spilled Uint8Array (> spill threshold) + literal "$t" key object across worker restart.
	h1 := startWorker(t, "build-u8", 1)
	h1.send(codemodewire.FrameInit, 0, "init-u8", codemodewire.InitPayload{
		ProtocolVersion:         codemodewire.ProtocolVersion,
		BuildID:                 "build-u8",
		BlobSpillThresholdBytes: 4096,
	})
	if rf := h1.readFrame(); rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}
	done1, blobs := h1.evalSimple(1, `
		const bigBuf = new Uint8Array(10 * 1024);
		bigBuf[0] = 0xaa;
		bigBuf[4096] = 0x55;
		bigBuf[bigBuf.length - 1] = 0xfe;
		const tricky = { "$t": "ref", id: 999 };
		return bigBuf.byteLength;
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: %+v", done1)
	}
	if len(done1.BlobIDs) != 1 || len(blobs) != 1 {
		t.Fatalf("expected 1 spilled Uint8Array blob, got ids=%v blobs=%d", done1.BlobIDs, len(blobs))
	}
	h1.send(codemodewire.FrameShutdown, 0, "bye", codemodewire.ShutdownPayload{})

	h2 := startWorker(t, "build-u8", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(1, `
		const ok = bigBuf instanceof Uint8Array &&
			bigBuf.byteLength === 10 * 1024 &&
			bigBuf[0] === 0xaa &&
			bigBuf[4096] === 0x55 &&
			bigBuf[bigBuf.length - 1] === 0xfe;
		return {
			bufOK: ok,
			trickyTag: tricky["$t"] === "ref" && tricky.id === 999,
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: %+v", done2)
	}
	var checks map[string]bool
	if err := json.Unmarshal(done2.Result, &checks); err != nil {
		t.Fatalf("unmarshal checks: %v", err)
	}
	for k, v := range checks {
		if !v {
			t.Errorf("check %q failed", k)
		}
	}

	// Verify checkpoint node limit enforcement reports CheckpointError without crashing VM.
	h3 := startWorker(t, "build-limits", 3)
	h3.send(codemodewire.FrameInit, 0, "init-lim", codemodewire.InitPayload{
		ProtocolVersion:     codemodewire.ProtocolVersion,
		BuildID:             "build-limits",
		CheckpointNodeLimit: 50,
	})
	rf := h3.readFrame()
	if rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}
	doneLim, _ := h3.evalSimple(1, `
		const many = [];
		for (let i = 0; i < 100; i++) many.push({ idx: i });
		return many.length;
	`)
	if !doneLim.OK {
		t.Fatalf("expected cell to succeed even when checkpoint exceeds node limit: %+v", doneLim)
	}
	if doneLim.CheckpointError == "" || len(doneLim.WorkspaceSnapshot) != 0 {
		t.Fatalf("expected CheckpointError and empty snapshot on node limit overflow, got cpErr=%q snapLen=%d", doneLim.CheckpointError, len(doneLim.WorkspaceSnapshot))
	}
}

func TestWorker_StringBlobSpillChunkedSurrogatesAndTotalCap(t *testing.T) {
	t.Parallel()

	t.Run("surrogate_pairs_across_chunk_boundary", func(t *testing.T) {
		t.Parallel()
		h1 := startWorker(t, "build-surrogate", 1)
		h1.initOK(nil, nil)

		// Place a 4-byte UTF-8 surrogate pair ("😀", 2 UTF-16 code units)
		// straddling both MaxBlobChunkBytes/3 (87381) and 65536 boundaries,
		// and exceed 256 KiB total UTF-8 bytes so multiple blob_chunk frames stream.
		h1.send(codemodewire.FrameEvalCell, 1, "cell-surr", codemodewire.EvalCellPayload{
			Code: `
				const boundary = Math.floor((256 * 1024) / 3);
				const prefix = "a".repeat(boundary - 1);
				const emoji = "\uD83D\uDE00";
				const mid = "\u4E2D".repeat(40000); // 120,000 UTF-8 bytes of 3-byte BMP chars
				const tail = "b".repeat(80000) + emoji + "Z";
				const hugeUnicode = prefix + emoji + mid + tail;
				return { len: hugeUnicode.length, boundary };
			`,
		})

		chunkCount := 0
		blobs := make(map[string]struct {
			kind string
			data []byte
		})
		bufs := make(map[string]*bytes.Buffer)
		kinds := make(map[string]string)
		var done1 codemodewire.CellDonePayload
		for {
			f := h1.readFrame()
			switch f.Type {
			case codemodewire.FrameBlobChunk:
				chunkCount++
				var ch codemodewire.BlobChunkPayload
				if err := codemodewire.DecodePayload(f, &ch); err != nil {
					t.Fatalf("decode blob_chunk: %v", err)
				}
				raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
				if err != nil {
					t.Fatalf("base64 decode: %v", err)
				}
				if len(raw) > codemodewire.MaxBlobChunkBytes {
					t.Fatalf("blob chunk %d len = %d, exceeds MaxBlobChunkBytes (%d)", ch.Seq, len(raw), codemodewire.MaxBlobChunkBytes)
				}
				if !utf8.Valid(raw) {
					t.Fatalf("blob chunk %d contains invalid UTF-8 (split multi-byte sequence or surrogate)", ch.Seq)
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
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &done1); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				goto saved
			default:
				t.Fatalf("unexpected frame %q", f.Type)
			}
		}
	saved:
		if !done1.OK {
			t.Fatalf("cell 1 failed: %+v", done1)
		}
		if chunkCount < 2 {
			t.Fatalf("expected multi-chunk string spill, got %d chunks", chunkCount)
		}
		h1.send(codemodewire.FrameShutdown, 0, "bye", codemodewire.ShutdownPayload{})

		h2 := startWorker(t, "build-surrogate", 2)
		h2.initOK(done1.WorkspaceSnapshot, blobs)
		done2, _ := h2.evalSimple(1, `
			const boundary = Math.floor((256 * 1024) / 3);
			const expected = "a".repeat(boundary - 1) + "\uD83D\uDE00" + "\u4E2D".repeat(40000) + "b".repeat(80000) + "\uD83D\uDE00" + "Z";
			return {
				exact: hugeUnicode === expected,
				no_replacement: hugeUnicode.indexOf("\uFFFD") === -1,
				emoji_intact: hugeUnicode.slice(boundary - 1, boundary + 1) === "\uD83D\uDE00",
			};
		`)
		if !done2.OK {
			t.Fatalf("verify cell failed: %+v", done2)
		}
		var checks map[string]bool
		if err := json.Unmarshal(done2.Result, &checks); err != nil {
			t.Fatalf("unmarshal checks: %v", err)
		}
		for k, v := range checks {
			if !v {
				t.Errorf("surrogate spill check %q failed", k)
			}
		}
	})

	t.Run("save_enforces_max_total_blob_bytes_without_partial_chunks", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-blob-cap", 1)
		h.send(codemodewire.FrameInit, 0, "init-cap", codemodewire.InitPayload{
			ProtocolVersion:         codemodewire.ProtocolVersion,
			BuildID:                 "build-blob-cap",
			BlobSpillThresholdBytes: 4096,
			MaxTotalBlobBytes:       16384,
		})
		if rf := h.readFrame(); rf.Type != codemodewire.FrameReady {
			t.Fatalf("expected ready, got %q", rf.Type)
		}

		done, blobs := h.evalSimple(1, `
			const s1 = "X".repeat(12000);
			const s2 = "Y".repeat(12000);
			return s1.length + s2.length;
		`)
		if !done.OK {
			t.Fatalf("expected cell to succeed when save exceeds total blob cap: %+v", done)
		}
		if done.CheckpointError == "" || len(done.WorkspaceSnapshot) != 0 {
			t.Fatalf("expected CheckpointError and empty snapshot when exceeding MaxTotalBlobBytes, got cpErr=%q snapLen=%d", done.CheckpointError, len(done.WorkspaceSnapshot))
		}
		if len(blobs) != 0 || len(done.BlobIDs) != 0 {
			t.Fatalf("expected 0 emitted blob_chunk frames when over cap, got blobs=%d blobIDs=%v", len(blobs), done.BlobIDs)
		}
	})
}

func TestWorker_InitializerlessConstAndDestructuringSyntaxErrors(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-decl-syntax", 1)
	h.initOK(nil, nil)

	invalidDecls := []string{
		`const x;`,
		`const { a };`,
		`let [x];`,
		`var { a };`,
		`const a = 1, b;`,
		`let p = 1, [q];`,
	}
	for i, code := range invalidDecls {
		done, _ := h.evalSimple(uint64(i+1), code)
		if done.OK {
			t.Errorf("code %q succeeded, want syntax error", code)
			continue
		}
		if done.ErrorCode != codemodewire.ErrCodeSyntax {
			t.Errorf("code %q error_code = %q, want %q (err=%q)", code, done.ErrorCode, codemodewire.ErrCodeSyntax, done.Error)
		}
	}

	// Valid initializer-less let/var remain supported, and var preserves existing value.
	doneSeed, _ := h.evalSimple(100, `var z = 42; let y = 7;`)
	if !doneSeed.OK {
		t.Fatalf("seed cell failed: %+v", doneSeed)
	}
	doneValid, _ := h.evalSimple(101, `
		let y;
		var z;
		let freshLet;
		var freshVar;
		return {
			y_reset: y === undefined,
			z_preserved: z === 42,
			fresh_let: freshLet === undefined,
			fresh_var: freshVar === undefined,
		};
	`)
	if !doneValid.OK {
		t.Fatalf("valid initializer-less let/var cell failed: %+v", doneValid)
	}
	var checks map[string]bool
	if err := json.Unmarshal(doneValid.Result, &checks); err != nil {
		t.Fatalf("unmarshal checks: %v", err)
	}
	for k, v := range checks {
		if !v {
			t.Errorf("valid let/var check %q failed", k)
		}
	}
}

func TestWorker_RemapsStackLineNumbersToOriginalCellLines(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "test-build", 1)
	h.initOK(nil, nil)

	t.Run("multi-line cell with comments and blank lines reports exact original line", func(t *testing.T) {
		code := strings.Join([]string{
			"// leading comment line 1",
			"",
			"const x = 10;",
			"// another comment line 4",
			"const y = 20;",
			"const z = notDefinedVar + x + y;",
			"return z;",
		}, "\n")
		h.send(codemodewire.FrameEvalCell, 1, "cell-line-1", codemodewire.EvalCellPayload{Code: code})
		f := h.readFrame()
		var done codemodewire.CellDonePayload
		if err := codemodewire.DecodePayload(f, &done); err != nil {
			t.Fatalf("decode done: %v", err)
		}
		if done.OK {
			t.Fatal("expected ReferenceError cell failure")
		}
		if !strings.Contains(done.Error, "cell:6") {
			t.Fatalf("error did not remap stack line to original line 6 (cell:6):\n%s", done.Error)
		}
	})

	t.Run("hoisted function error reports exact original line inside function body", func(t *testing.T) {
		code := strings.Join([]string{
			"const base = 1;",
			"function boom() {",
			"  const a = 2;",
			"  return missingInsideFn + a;",
			"}",
			"return boom();",
		}, "\n")
		h.send(codemodewire.FrameEvalCell, 2, "cell-line-2", codemodewire.EvalCellPayload{Code: code})
		f := h.readFrame()
		var done codemodewire.CellDonePayload
		if err := codemodewire.DecodePayload(f, &done); err != nil {
			t.Fatalf("decode done: %v", err)
		}
		if done.OK {
			t.Fatal("expected ReferenceError inside hoisted function")
		}
		if !strings.Contains(done.Error, "cell:4") {
			t.Fatalf("error did not remap hoisted function line to original line 4 (cell:4):\n%s", done.Error)
		}
	})
}

func TestWorker_SparseArrayCheckpointRoundTripPreservesHolesAndNodeBudget(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "sparse-v1", 1)
	h1.initOK(nil, nil)

	h1.send(codemodewire.FrameEvalCell, 1, "c1", codemodewire.EvalCellPayload{
		Code: `
const tbl = new Array(100000);
tbl[42] = "hit";
tbl[99999] = "end";
return { len: tbl.length, has0: 0 in tbl, at42: tbl[42] };
`,
	})
	f1 := h1.readFrame()
	var done1 codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(f1, &done1); err != nil {
		t.Fatalf("decode done1: %v", err)
	}
	if !done1.OK || done1.CheckpointError != "" || len(done1.WorkspaceSnapshot) == 0 {
		t.Fatalf("cell 1 done = ok:%v cpErr:%q snapLen:%d", done1.OK, done1.CheckpointError, len(done1.WorkspaceSnapshot))
	}

	h2 := startWorker(t, "sparse-v1", 2)
	h2.send(codemodewire.FrameInit, 0, "", codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           "sparse-v1",
		WorkspaceSnapshot: done1.WorkspaceSnapshot,
	})
	readyFrame := h2.readFrame()
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(readyFrame, &ready); err != nil {
		t.Fatalf("decode ready: %v", err)
	}
	if !ready.OK {
		t.Fatalf("cold restore failed on saved 100k sparse array: code=%q err=%q", ready.ErrorCode, ready.Error)
	}

	h2.send(codemodewire.FrameEvalCell, 1, "c2", codemodewire.EvalCellPayload{
		Code: `return { len: tbl.length, has0: 0 in tbl, has42: 42 in tbl, at42: tbl[42], atEnd: tbl[99999] };`,
	})
	f2 := h2.readFrame()
	var done2 codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(f2, &done2); err != nil {
		t.Fatalf("decode done2: %v", err)
	}
	if !done2.OK || !strings.Contains(string(done2.Result), `"len":100000`) || !strings.Contains(string(done2.Result), `"has0":false`) || !strings.Contains(string(done2.Result), `"at42":"hit"`) || !strings.Contains(string(done2.Result), `"atEnd":"end"`) {
		t.Fatalf("restored sparse array result = %s (ok=%v err=%q)", string(done2.Result), done2.OK, done2.Error)
	}
}

func TestWorker_DeduplicatedBlobsKeepIndependentU8CopiesAndSeparateStringKind(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "dedup-v1", 1)
	h1.send(codemodewire.FrameInit, 0, "init-1", codemodewire.InitPayload{
		ProtocolVersion:         codemodewire.ProtocolVersion,
		BuildID:                 "dedup-v1",
		BlobSpillThresholdBytes: 1024,
	})
	var ready1 codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(h1.readFrame(), &ready1); err != nil || !ready1.OK {
		t.Fatalf("init1: %+v err=%v", ready1, err)
	}

	h1.send(codemodewire.FrameEvalCell, 1, "c1", codemodewire.EvalCellPayload{
		Code: `
const s = "A".repeat(2048);
const a = new Uint8Array(2048);
const b = new Uint8Array(2048);
a.fill(65);
b.fill(65);
const alias = a;
return { sameBytes: a[0] === 65 && b[0] === 65 };
`,
	})
	// Collect streamed blobs and cell_done, simulating host content-hash deduplication
	// where all three >1 KiB values collapse to a single content hash "hash_aaaa".
	blobBufs := map[string]*bytes.Buffer{}
	var done1 codemodewire.CellDonePayload
	for {
		f := h1.readFrame()
		if f.Type == codemodewire.FrameBlobChunk {
			var ch codemodewire.BlobChunkPayload
			if err := codemodewire.DecodePayload(f, &ch); err != nil {
				t.Fatalf("decode blob chunk: %v", err)
			}
			raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
			if err != nil {
				t.Fatalf("decode b64: %v", err)
			}
			if blobBufs[ch.BlobID] == nil {
				blobBufs[ch.BlobID] = &bytes.Buffer{}
			}
			blobBufs[ch.BlobID].Write(raw)
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done1); err != nil {
				t.Fatalf("decode done1: %v", err)
			}
			break
		}
	}
	if !done1.OK || len(blobBufs) == 0 {
		t.Fatalf("cell 1 done = ok:%v err:%q blobs:%d", done1.OK, done1.Error, len(blobBufs))
	}
	// Rewrite every worker-local blob id in snapshot to one shared content hash.
	const sharedHash = "shared_content_hash_aaaa"
	rewritten := string(done1.WorkspaceSnapshot)
	var sharedBytes []byte
	for oldID, buf := range blobBufs {
		rewritten = strings.ReplaceAll(rewritten, `"`+oldID+`"`, `"`+sharedHash+`"`)
		sharedBytes = buf.Bytes()
	}

	h2 := startWorker(t, "dedup-v1", 2)
	h2.send(codemodewire.FrameInit, 0, "", codemodewire.InitPayload{
		ProtocolVersion:         codemodewire.ProtocolVersion,
		BuildID:                 "dedup-v1",
		BlobSpillThresholdBytes: 1024,
		WorkspaceSnapshot:       json.RawMessage(rewritten),
		BlobIDs:                 []string{sharedHash},
	})
	h2.send(codemodewire.FrameBlobChunk, 0, "", codemodewire.BlobChunkPayload{
		BlobID:     sharedHash,
		Kind:       "string",
		Seq:        0,
		DataBase64: base64.StdEncoding.EncodeToString(sharedBytes),
		TotalBytes: len(sharedBytes),
		EOF:        true,
	})
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(h2.readFrame(), &ready); err != nil {
		t.Fatalf("decode ready: %v", err)
	}
	if !ready.OK {
		t.Fatalf("cold restore with shared content hash failed: code=%q err=%q", ready.ErrorCode, ready.Error)
	}

	h2.send(codemodewire.FrameEvalCell, 1, "c2", codemodewire.EvalCellPayload{
		Code: `
a[0] = 99;
return {
  strType: typeof s,
  strLen: s.length,
  aIsU8: a instanceof Uint8Array,
  bIsU8: b instanceof Uint8Array,
  a0: a[0],
  b0: b[0],
  aliasSame: alias === a && alias[0] === 99,
};
`,
	})
	var done2 codemodewire.CellDonePayload
	for {
		f := h2.readFrame()
		if f.Type == codemodewire.FrameBlobChunk {
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done2); err != nil {
				t.Fatalf("decode done2: %v", err)
			}
			break
		}
	}
	got := string(done2.Result)
	if !done2.OK ||
		!strings.Contains(got, `"strType":"string"`) ||
		!strings.Contains(got, `"aIsU8":true`) ||
		!strings.Contains(got, `"bIsU8":true`) ||
		!strings.Contains(got, `"a0":99`) ||
		!strings.Contains(got, `"b0":65`) ||
		!strings.Contains(got, `"aliasSame":true`) {
		t.Fatalf("dedup restore result = %s (ok=%v err=%q)", got, done2.OK, done2.Error)
	}
}

func TestWorker_ChunksLargeConsoleOutputAndLargeReturnOver4MiB(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "large-out-v1", 1)
	h.initOK(nil, nil)

	// 1. console.log > 4 MiB must stream in bounded FrameCellOutput chunks, never drop silently.
	h.send(codemodewire.FrameEvalCell, 1, "c-print", codemodewire.EvalCellPayload{
		Code: `console.log("P".repeat(4_500_000)); return "printed";`,
	})
	var printedBytes int
	var done1 codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameCellOutput {
			var out codemodewire.CellOutputPayload
			if err := codemodewire.DecodePayload(f, &out); err != nil {
				t.Fatalf("decode cell_output: %v", err)
			}
			printedBytes += len(out.Data)
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done1); err != nil {
				t.Fatalf("decode done1: %v", err)
			}
			break
		}
	}
	if !done1.OK || printedBytes < 4_500_000 {
		t.Fatalf("large console.log: ok=%v printedBytes=%d, want >= 4500000", done1.OK, printedBytes)
	}

	// 2. Returning a > 4 MiB string must stream in bounded chunks and keep cell_done valid (worker stays alive).
	h.send(codemodewire.FrameEvalCell, 2, "c-ret", codemodewire.EvalCellPayload{
		Code: `return "R".repeat(4_500_000);`,
	})
	var retBuf strings.Builder
	var retChunks int
	var done2 codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameCellOutput {
			var out codemodewire.CellOutputPayload
			if err := codemodewire.DecodePayload(f, &out); err != nil {
				t.Fatalf("decode ret cell_output: %v", err)
			}
			wantCont := retChunks > 0
			if out.Continuation != wantCont {
				t.Fatalf("ret chunk %d Continuation = %v, want %v", retChunks, out.Continuation, wantCont)
			}
			retChunks++
			retBuf.WriteString(out.Data)
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done2); err != nil {
				t.Fatalf("decode done2: %v", err)
			}
			break
		}
	}
	totalRet := retBuf.Len() + len(done2.Result) + len(done2.ResultText)
	if !done2.OK || totalRet < 4_500_000 {
		t.Fatalf("large return: ok=%v totalRet=%d err=%q, want >= 4500000", done2.OK, totalRet, done2.Error)
	}
	if retChunks < 2 || !json.Valid([]byte(retBuf.String())) {
		t.Fatalf("chunked JSON return invalid (chunks=%d len=%d)", retChunks, retBuf.Len())
	}
}

func TestWorker_DirectPromiseReturnAllowsMicrotaskHostCallWhilePlainReturnFencesDetached(t *testing.T) {
	t.Parallel()

	h := startWorker(t, "build-promise-ret", 1)
	h.send(codemodewire.FrameInit, 0, "init-pr", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         "build-promise-ret",
	})
	if rf := h.readFrame(); rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}

	// 1. Returning a promise that schedules __hostCall in a microtask (same pattern
	// as `return tools.read_file(...)` or `return llm.map(...)`) must keep host calls
	// open until the returned promise settles.
	h.send(codemodewire.FrameEvalCell, 1, "c-ret-promise", codemodewire.EvalCellPayload{
		Code: `return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: {} })));`,
	})
	var sawHostCall bool
	var done1 codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameHostCall {
			sawHostCall = true
			h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
				OK:     true,
				Result: json.RawMessage(`{"content":"hello-from-microtask"}`),
			})
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done1); err != nil {
				t.Fatalf("decode done1: %v", err)
			}
			break
		}
	}
	if !sawHostCall || !done1.OK {
		t.Fatalf("direct promise return: sawHostCall=%v ok=%v err=%q, want sawHostCall=true ok=true", sawHostCall, done1.OK, done1.Error)
	}
	if !strings.Contains(string(done1.Result), "hello-from-microtask") {
		t.Fatalf("direct promise return result = %s, want hello-from-microtask", string(done1.Result))
	}

	// 2. A plain non-promise return must still synchronously fence detached microtask host calls.
	h.send(codemodewire.FrameEvalCell, 2, "c-ret-plain", codemodewire.EvalCellPayload{
		Code: `Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "detached", args: {} })).catch(() => {})); return "plain-ok";`,
	})
	var detachedHostCall bool
	var done2 codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameHostCall {
			detachedHostCall = true
			h.send(codemodewire.FrameHostResponse, 2, f.ReqID, codemodewire.HostResponsePayload{
				OK:     true,
				Result: json.RawMessage(`"leaked"`),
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
	if detachedHostCall {
		t.Fatal("detached microtask emitted host_call after plain synchronous return")
	}
	if !done2.OK || string(done2.Result) != `"plain-ok"` {
		t.Fatalf("plain return = ok:%v result:%s err:%q, want ok=true result=\"plain-ok\"", done2.OK, string(done2.Result), done2.Error)
	}

	// 3. Same-line block return without semicolon or newline before '}' must compile cleanly.
	done3, _ := h.evalSimple(3, `const done = true; const result = { ok: 42 }; if (done) { return result }`)
	if !done3.OK || string(done3.Result) != `{"ok":42}` {
		t.Fatalf("same-line block return = ok:%v result:%s err:%q, want ok=true result={\"ok\":42}", done3.OK, string(done3.Result), done3.Error)
	}
	done4, _ := h.evalSimple(4, `if (true) { return { ok: 7 } }`)
	if !done4.OK || string(done4.Result) != `{"ok":7}` {
		t.Fatalf("same-line object block return = ok:%v result:%s err:%q, want ok=true result={\"ok\":7}", done4.OK, string(done4.Result), done4.Error)
	}
}

func TestWorker_BootstrapReadFileRawHonorsNumberedMode(t *testing.T) {
	t.Parallel()

	bootstrapBytes, err := os.ReadFile(filepath.Join("..", "..", "agent", "internal", "codemode", "bootstrap.js"))
	if err != nil {
		t.Fatalf("read bootstrap.js: %v", err)
	}
	h := startWorker(t, "build-raw-mode", 1)
	h.send(codemodewire.FrameInit, 0, "init-raw", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         "build-raw-mode",
		BootstrapJS:     string(bootstrapBytes),
	})
	if rf := h.readFrame(); rf.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", rf.Type)
	}

	h.send(codemodewire.FrameEvalCell, 1, "c-raw", codemodewire.EvalCellPayload{
		Code: `
			const unnumbered = await tools.read_file({ file_path: "huge.log", offset: -2 });
			const numberedTab = await tools.read_file({ file_path: "small.log", offset: 10, limit: 2 });
			const numberedColon = await tools.read_file({ file_path: "indented.log", offset: 1, limit: 2 });
			return {
				unnumbered: unnumbered.raw,
				numbered_tab: numberedTab.raw,
				numbered_colon: numberedColon.raw,
			};
		`,
	})
	responses := []string{
		`{"path":"huge.log","content":"12:34:56 INFO started\n23:59:59 WARN done\n","offset":-2,"truncated":false,"numbered":false}`,
		`{"path":"small.log","content":"10\t12:34:56 INFO\n11\t23:59:59 WARN\n","offset":10,"truncated":false,"numbered":true,"start_line":10,"end_line":11}`,
		`{"path":"indented.log","content":"1:\tindented\n2:12:34:56 INFO\n","offset":1,"truncated":false,"numbered":true,"start_line":1,"end_line":2}`,
	}
	idx := 0
	var done codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameHostCall {
			if idx >= len(responses) {
				t.Fatalf("unexpected extra host_call #%d", idx)
			}
			h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
				OK:     true,
				Result: json.RawMessage(responses[idx]),
			})
			idx++
			continue
		}
		if f.Type == codemodewire.FrameCellDone {
			if err := codemodewire.DecodePayload(f, &done); err != nil {
				t.Fatalf("decode done: %v", err)
			}
			break
		}
	}
	if !done.OK {
		t.Fatalf("cell failed: %+v", done)
	}
	var got struct {
		Unnumbered    string `json:"unnumbered"`
		NumberedTab   string `json:"numbered_tab"`
		NumberedColon string `json:"numbered_colon"`
	}
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("unmarshal result: %v (%s)", err, string(done.Result))
	}
	if got.Unnumbered != "12:34:56 INFO started\n23:59:59 WARN done\n" {
		t.Fatalf("unnumbered.raw = %q, want original timestamps preserved", got.Unnumbered)
	}
	if got.NumberedTab != "12:34:56 INFO\n23:59:59 WARN\n" {
		t.Fatalf("numberedTab.raw = %q, want line prefixes stripped", got.NumberedTab)
	}
	if got.NumberedColon != "\tindented\n12:34:56 INFO\n" {
		t.Fatalf("numberedColon.raw = %q, want only colon line prefixes stripped", got.NumberedColon)
	}
}
