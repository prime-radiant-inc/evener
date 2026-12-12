package codeworker_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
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

// sendInit performs the one init handshake a worker accepts — init frame, any
// blob chunks, ready — and returns the decoded ready payload, failing the test
// unless the worker reports OK. BlobIDs is derived from blobs.
func (h *testHarness) sendInit(payload codemodewire.InitPayload, blobs map[string]struct {
	kind string
	data []byte
}) codemodewire.ReadyPayload {
	h.t.Helper()
	for id := range blobs {
		payload.BlobIDs = append(payload.BlobIDs, id)
	}
	h.send(codemodewire.FrameInit, 0, "init-1", payload)
	for _, id := range payload.BlobIDs {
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

func (h *testHarness) initOK(snapshot json.RawMessage, blobs map[string]struct {
	kind string
	data []byte
}) codemodewire.ReadyPayload {
	h.t.Helper()
	return h.sendInit(codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           h.buildID,
		WorkspaceSnapshot: snapshot,
	}, blobs)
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

func TestRemapCellStack_HandlesColumnLessAndColumnedFrames(t *testing.T) {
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

func TestWorker_BoundsOversizedCheckpointErrorToFitCellDoneFrame(t *testing.T) {
	t.Parallel()

	h := startWorker(t, "build-checkpoint-error-bound", 1)
	h.initOK(nil, nil)

	// A workspace getter that throws a message larger than the wire frame limit
	// must not sink the successful cell: the checkpoint failure is reported in a
	// bounded CheckpointError while the cell result still arrives.
	done, _ := h.evalSimple(1, `
		const hugeGetter = {
			get explode() { throw new Error("E".repeat(5 * 1024 * 1024)); },
		};
		return { saved: 42 };
	`)
	if !done.OK {
		t.Fatalf("cell failed even though only checkpointing failed: %+v", done)
	}
	if string(done.Result) != `{"saved":42}` {
		t.Fatalf("Result = %s, want {\"saved\":42}", string(done.Result))
	}
	if done.CheckpointError == "" {
		t.Fatal("expected a CheckpointError from the throwing workspace getter")
	}
	if len(done.CheckpointError) >= codemodewire.MaxFrameBytes/4 {
		t.Fatalf("CheckpointError is %d bytes, not bounded well below the %d-byte frame limit",
			len(done.CheckpointError), codemodewire.MaxFrameBytes)
	}

	h.send(codemodewire.FrameShutdown, 0, "shutdown-checkpoint-error-bound", codemodewire.ShutdownPayload{})
	if err := h.waitErr(); err != nil {
		t.Fatalf("worker Run after bounded checkpoint error = %v, want nil", err)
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
		`for (var { a }; a === undefined; a = 1) {}`,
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

func TestWorker_Round1Fixes_ProtoRestoreBoundedErrorRetainedResolverAndForAwait(t *testing.T) {
	t.Parallel()

	t.Run("own __proto__ property survives cold restore without mutating prototype", func(t *testing.T) {
		t.Parallel()
		h1 := startWorker(t, "build-proto", 1)
		h1.initOK(nil, nil)
		done1, blobs := h1.evalSimple(1, `
			const parsed = JSON.parse('{"__proto__":{"polluted":1},"ok":2}');
			return Object.prototype.hasOwnProperty.call(parsed, "__proto__");
		`)
		if !done1.OK || string(done1.Result) != "true" {
			t.Fatalf("cell 1 = ok:%v result:%s err:%q", done1.OK, string(done1.Result), done1.Error)
		}

		h2 := startWorker(t, "build-proto", 2)
		h2.initOK(done1.WorkspaceSnapshot, blobs)
		done2, _ := h2.evalSimple(2, `
			return {
				has_own: Object.prototype.hasOwnProperty.call(parsed, "__proto__"),
				polluted: parsed["__proto__"] && parsed["__proto__"].polluted,
				same_proto: Object.getPrototypeOf(parsed) === Object.prototype,
				ok: parsed.ok,
			};
		`)
		if !done2.OK {
			t.Fatalf("cell 2 failed: %+v", done2)
		}
		var got struct {
			HasOwn    bool `json:"has_own"`
			Polluted  int  `json:"polluted"`
			SameProto bool `json:"same_proto"`
			OK        int  `json:"ok"`
		}
		if err := json.Unmarshal(done2.Result, &got); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
		}
		if !got.HasOwn || got.Polluted != 1 || !got.SameProto || got.OK != 2 {
			t.Fatalf("restored __proto__ object = %+v, want hasOwn=true polluted=1 sameProto=true ok=2", got)
		}
	})

	t.Run("over-4MiB thrown error returns bounded cell_done and keeps worker alive", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-big-err", 1)
		h.initOK(nil, nil)
		done1, _ := h.evalSimple(1, `throw new Error("E".repeat(4_500_000));`)
		if done1.OK || done1.ErrorCode != codemodewire.ErrCodeRuntime {
			t.Fatalf("big error cell_done = ok:%v code:%q, want ok=false code=runtime_error", done1.OK, done1.ErrorCode)
		}
		if !strings.Contains(done1.Error, "truncated") {
			t.Fatalf("expected truncated indicator in bounded error, got len=%d", len(done1.Error))
		}
		// Worker must stay alive for the next cell.
		done2, _ := h.evalSimple(2, `return "alive-after-big-error";`)
		if !done2.OK || string(done2.Result) != `"alive-after-big-error"` {
			t.Fatalf("follow-up cell after big error = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
		}
	})

	t.Run("retained resolver from unsettled cell 1 does not hijack or settle cell 2", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-retained-res", 1)
		h.initOK(nil, nil)

		done1, _ := h.evalSimple(1, `
			let resolve1;
			const p1 = new Promise((r) => { resolve1 = r; });
			return await p1;
		`)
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
	})

	t.Run("for await loop direct promise return keeps host calls open until promise settles", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-for-await", 1)
		h.initOK(nil, nil)

		h.send(codemodewire.FrameEvalCell, 1, "c-for-await", codemodewire.EvalCellPayload{
			Code: `
				async function* items() { yield 1; }
				for await (const _ of items()) {
					return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: {} })));
				}
			`,
		})
		var sawHostCall bool
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				sawHostCall = true
				h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: json.RawMessage(`"for-await-ok"`),
				})
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode done: %v", err)
				}
				break
			}
		}
		if !sawHostCall || !done.OK || string(done.Result) != `"for-await-ok"` {
			t.Fatalf("for await direct return = sawHostCall:%v ok:%v result:%s err:%q, want for-await-ok", sawHostCall, done.OK, string(done.Result), done.Error)
		}
	})
}

func TestWorker_Round2Fixes_SubarraySharingShutdownInterruptAndReturnKeywordContexts(t *testing.T) {
	t.Parallel()

	t.Run("Uint8Array subarray shares backing ArrayBuffer after restore while independent arrays stay isolated", func(t *testing.T) {
		t.Parallel()
		h1 := startWorker(t, "build-subarr", 1)
		h1.initOK(nil, nil)
		done1, blobs := h1.evalSimple(1, `
			const base = new Uint8Array([10, 20, 30, 40, 50]);
			const view = base.subarray(1, 4);
			const indep = new Uint8Array([10, 20, 30, 40, 50]);
			return [base.length, view.length, indep.length];
		`)
		if !done1.OK {
			t.Fatalf("cell 1 failed: %+v", done1)
		}

		h2 := startWorker(t, "build-subarr", 2)
		h2.initOK(done1.WorkspaceSnapshot, blobs)
		done2, _ := h2.evalSimple(2, `
			view[0] = 99;
			indep[1] = 77;
			return {
				same_buf: view.buffer === base.buffer,
				base_at_1: base[1],
				indep_at_1: indep[1],
				view_offset: view.byteOffset,
				view_len: view.byteLength,
			};
		`)
		if !done2.OK {
			t.Fatalf("cell 2 failed: %+v", done2)
		}
		var got struct {
			SameBuf    bool `json:"same_buf"`
			BaseAt1    int  `json:"base_at_1"`
			IndepAt1   int  `json:"indep_at_1"`
			ViewOffset int  `json:"view_offset"`
			ViewLen    int  `json:"view_len"`
		}
		if err := json.Unmarshal(done2.Result, &got); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
		}
		if !got.SameBuf || got.BaseAt1 != 99 || got.IndepAt1 != 77 || got.ViewOffset != 1 || got.ViewLen != 3 {
			t.Fatalf("restored subarray state = %+v, want same_buf=true base_at_1=99 indep_at_1=77 offset=1 len=3", got)
		}
	})

	t.Run("shutdown frame interrupts non-terminating loop and exits worker cleanly", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-shut-loop", 1)
		h.initOK(nil, nil)

		h.send(codemodewire.FrameEvalCell, 1, "c-inf", codemodewire.EvalCellPayload{
			Code: `while (true) {}`,
		})
		h.send(codemodewire.FrameShutdown, 0, "shut-1", codemodewire.ShutdownPayload{Reason: "test_shutdown"})
		select {
		case <-h.doneCh:
		// TRIPWIRE: FrameShutdown interrupts the active QuickJS loop immediately; 3s only fires on hang.
		case <-time.After(3 * time.Second):
			t.Fatal("worker hung in infinite loop after FrameShutdown")
		}
	})

	t.Run("stdin EOF interrupts non-terminating loop and exits worker cleanly", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-eof-loop", 1)
		h.initOK(nil, nil)

		h.send(codemodewire.FrameEvalCell, 1, "c-inf-eof", codemodewire.EvalCellPayload{
			Code: `while (true) {}`,
		})
		_ = h.inW.Close()
		select {
		case <-h.doneCh:
		// TRIPWIRE: stdin EOF interrupts the active QuickJS loop immediately; 3s only fires on hang.
		case <-time.After(3 * time.Second):
			t.Fatal("worker hung in infinite loop after stdin EOF")
		}
	})

	t.Run("member division after .return and iterator return() method compile and run cleanly", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-ret-ctx", 1)
		h.initOK(nil, nil)

		done1, _ := h.evalSimple(1, `
			const portfolio = { return: 250 };
			const iter = {
				closed: false,
				next() { return { value: 1, done: false }; },
				return() { this.closed = true; return { value: undefined, done: true }; },
			};
			const closedRes = iter.return();
			return { pct: portfolio.return / 100, closed: iter.closed, done: closedRes.done };
		`)
		if !done1.OK {
			t.Fatalf("cell failed: %+v", done1)
		}
		var got struct {
			Pct    float64 `json:"pct"`
			Closed bool    `json:"closed"`
			Done   bool    `json:"done"`
		}
		if err := json.Unmarshal(done1.Result, &got); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, string(done1.Result))
		}
		if got.Pct != 2.5 || !got.Closed || !got.Done {
			t.Fatalf("got = %+v, want pct=2.5 closed=true done=true", got)
		}
	})
}

func TestWorker_Round3Fixes_ArrayBufferRestoreClassPropAndMultilineDestructureLines(t *testing.T) {
	t.Parallel()

	t.Run("standalone ArrayBuffer and Uint8Array view survive restore with shared storage", func(t *testing.T) {
		t.Parallel()
		h1 := startWorker(t, "build-ab", 1)
		h1.initOK(nil, nil)
		done1, blobs := h1.evalSimple(1, `
			const buffer = new ArrayBuffer(8);
			const view = new Uint8Array(buffer, 2, 4);
			view.set([11, 22, 33, 44]);
			const bigBuffer = new ArrayBuffer(300 * 1024);
			const bigView = new Uint8Array(bigBuffer);
			bigView[0] = 0x11;
			bigView[bigView.length - 1] = 0x22;
			const indep = new Uint8Array([11, 22, 33, 44]);
			return [buffer.byteLength, view.length, bigView.length];
		`)
		if !done1.OK {
			t.Fatalf("cell 1 failed: %+v", done1)
		}
		if len(blobs) != 1 {
			t.Fatalf("expected the 300 KiB ArrayBuffer to spill into one blob, got %d", len(blobs))
		}

		h2 := startWorker(t, "build-ab", 2)
		h2.initOK(done1.WorkspaceSnapshot, blobs)
		done2, _ := h2.evalSimple(2, `
			const full = new Uint8Array(buffer);
			view[1] = 88;
			indep[1] = 55;
			bigView[1] = 0x33;
			return {
				is_ab: buffer instanceof ArrayBuffer,
				same_buf: view.buffer === buffer,
				full_at_3: full[3],
				view_bytes: Array.from(view),
				indep_at_1: indep[1],
				is_big_ab: bigBuffer instanceof ArrayBuffer,
				big_same_buf: bigView.buffer === bigBuffer,
				big_bytes: [new Uint8Array(bigBuffer)[0], new Uint8Array(bigBuffer)[1], bigView[bigView.length - 1], bigBuffer.byteLength],
			};
		`)
		if !done2.OK {
			t.Fatalf("cell 2 failed: %+v", done2)
		}
		var got struct {
			IsAB       bool  `json:"is_ab"`
			SameBuf    bool  `json:"same_buf"`
			FullAt3    int   `json:"full_at_3"`
			ViewBytes  []int `json:"view_bytes"`
			IndepAt1   int   `json:"indep_at_1"`
			IsBigAB    bool  `json:"is_big_ab"`
			BigSameBuf bool  `json:"big_same_buf"`
			BigBytes   []int `json:"big_bytes"`
		}
		if err := json.Unmarshal(done2.Result, &got); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
		}
		if !got.IsAB || !got.SameBuf || got.FullAt3 != 88 || got.IndepAt1 != 55 || len(got.ViewBytes) != 4 || got.ViewBytes[0] != 11 || got.ViewBytes[1] != 88 {
			t.Fatalf("restored ArrayBuffer+view = %+v", got)
		}
		if !got.IsBigAB || !got.BigSameBuf || len(got.BigBytes) != 4 ||
			got.BigBytes[0] != 0x11 || got.BigBytes[1] != 0x33 || got.BigBytes[2] != 0x22 || got.BigBytes[3] != 300*1024 {
			t.Fatalf("restored spilled ArrayBuffer = %+v", got)
		}
	})

	t.Run("unquoted class property key does not hide subsequent promise return", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-class-prop", 1)
		h.initOK(nil, nil)

		h.send(codemodewire.FrameEvalCell, 1, "c-class-prop", codemodewire.EvalCellPayload{
			Code: `
				const meta = { class: "widget", function: "fn" };
				return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: meta })));
			`,
		})
		var sawHostCall bool
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				sawHostCall = true
				h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: json.RawMessage(`"class-prop-ok"`),
				})
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode done: %v", err)
				}
				break
			}
		}
		if !sawHostCall || !done.OK || string(done.Result) != `"class-prop-ok"` {
			t.Fatalf("class prop return = sawHostCall:%v ok:%v result:%s err:%q", sawHostCall, done.OK, string(done.Result), done.Error)
		}
	})

	t.Run("multiline destructuring default throw reports exact failing line", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-ml-destr", 1)
		h.initOK(nil, nil)

		// Line 1: function boom() { throw new Error("kaboom"); }
		// Line 2: const {
		// Line 3:   a,
		// Line 4:   b = boom(),
		// Line 5: } = {};
		done, _ := h.evalSimple(1, strings.Join([]string{
			`function boom() { throw new Error("kaboom"); }`,
			`const {`,
			`  a,`,
			`  b = boom(),`,
			`} = {};`,
		}, "\n"))
		if done.OK {
			t.Fatal("expected boom() to throw")
		}
		if !strings.Contains(done.Error, "(cell:4") {
			t.Fatalf("multiline destructuring stack should point to cell:4, got:\n%s", done.Error)
		}
	})
}

func TestWorker_Round4Fixes_ArrayPropsKeywordMemberNullProtoReturnAndCatchMethod(t *testing.T) {
	t.Parallel()

	t.Run("arrays with enumerable named properties preserve properties holes and shared refs across restore", func(t *testing.T) {
		t.Parallel()
		h1 := startWorker(t, "build-arr-props", 1)
		h1.initOK(nil, nil)
		done1, blobs := h1.evalSimple(1, `
			const rows = [10, 20];
			rows.source = "db";
			const sparse = [1, , 3];
			sparse.meta = sparse;
			return [rows.length, rows.source];
		`)
		if !done1.OK {
			t.Fatalf("cell 1 failed: %+v", done1)
		}

		h2 := startWorker(t, "build-arr-props", 2)
		h2.initOK(done1.WorkspaceSnapshot, blobs)
		done2, _ := h2.evalSimple(2, `
			return {
				rows_is_arr: Array.isArray(rows),
				rows_len: rows.length,
				rows_vals: [rows[0], rows[1]],
				rows_source: rows.source,
				sparse_is_arr: Array.isArray(sparse),
				sparse_len: sparse.length,
				sparse_has_hole: !(1 in sparse),
				sparse_self: sparse.meta === sparse,
			};
		`)
		if !done2.OK {
			t.Fatalf("cell 2 failed: %+v", done2)
		}
		var got struct {
			RowsIsArr     bool   `json:"rows_is_arr"`
			RowsLen       int    `json:"rows_len"`
			RowsVals      []int  `json:"rows_vals"`
			RowsSource    string `json:"rows_source"`
			SparseIsArr   bool   `json:"sparse_is_arr"`
			SparseLen     int    `json:"sparse_len"`
			SparseHasHole bool   `json:"sparse_has_hole"`
			SparseSelf    bool   `json:"sparse_self"`
		}
		if err := json.Unmarshal(done2.Result, &got); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
		}
		if !got.RowsIsArr || got.RowsLen != 2 || len(got.RowsVals) != 2 || got.RowsVals[0] != 10 || got.RowsVals[1] != 20 || got.RowsSource != "db" || !got.SparseIsArr || got.SparseLen != 3 || !got.SparseHasHole || !got.SparseSelf {
			t.Fatalf("restored arrays with props = %+v", got)
		}
	})

	t.Run("semicolon-free keyword member access before return compiles and persists binding", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-kw-member", 1)
		h.initOK(nil, nil)
		done1, _ := h.evalSimple(1, strings.Join([]string{
			`const row = { class: "primary" }`,
			`const label = row.class`,
			`return label`,
		}, "\n"))
		if !done1.OK || string(done1.Result) != `"primary"` {
			t.Fatalf("cell 1 = ok:%v result:%s err:%q", done1.OK, string(done1.Result), done1.Error)
		}
		done2, _ := h.evalSimple(2, `return label;`)
		if !done2.OK || string(done2.Result) != `"primary"` {
			t.Fatalf("cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
		}
	})

	t.Run("returning null-prototype dictionary with BigInt rejects cleanly instead of unsettled_promise", func(t *testing.T) {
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
	})

	t.Run("shorthand catch method return is never rewritten as a cell return", func(t *testing.T) {
		t.Parallel()
		src := strings.Join([]string{
			`const handler = {`,
			`  catch() {`,
			`    return "inner-catch";`,
			`  },`,
			`};`,
			`return Promise.resolve().then(() => globalThis.__hostCall("tool", JSON.stringify({ name: "read_file", args: { got: handler.catch() } })));`,
		}, "\n")
		compiled, _, err := codeworker.CompileCellMapped(src)
		if err != nil {
			t.Fatalf("CompileCellMapped: %v", err)
		}
		if strings.Contains(compiled, `__evener_ret__(("inner-catch"))`) || strings.Contains(compiled, `__evener_ret__(( "inner-catch"))`) {
			t.Fatalf("shorthand catch() method return was rewritten as cell return:\n%s", compiled)
		}

		h := startWorker(t, "build-catch-method", 1)
		h.initOK(nil, nil)
		h.send(codemodewire.FrameEvalCell, 1, "c-catch-method", codemodewire.EvalCellPayload{Code: src})
		var sawHostCall bool
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				sawHostCall = true
				h.send(codemodewire.FrameHostResponse, 1, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: json.RawMessage(`"catch-method-ok"`),
				})
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode done: %v", err)
				}
				break
			}
		}
		if !sawHostCall || !done.OK || string(done.Result) != `"catch-method-ok"` {
			t.Fatalf("catch method cell = sawHostCall:%v ok:%v result:%s err:%q", sawHostCall, done.OK, string(done.Result), done.Error)
		}
	})

	t.Run("control flow returns async generators and trailing comments compile accurately", func(t *testing.T) {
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
	})
}

func TestWorker_Round5Fixes_HoistedSemicolonBoundedManifestAndCancelDuringBlobStream(t *testing.T) {
	t.Parallel()

	t.Run("hoisted function between semicolon-free call and array expression preserves statement boundary", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-hoist-semi", 1)
		h.initOK(nil, nil)
		done, _ := h.evalSimple(1, strings.Join([]string{
			`const out = []`,
			`console.log("start")`,
			`function helper(x) { return x * 2; }`,
			`[1, 2].map(helper).forEach(v => out.push(v))`,
			`return out`,
		}, "\n"))
		if !done.OK || string(done.Result) != `[2,4]` {
			t.Fatalf("hoisted semi cell = ok:%v result:%s err:%q", done.OK, string(done.Result), done.Error)
		}
	})

	t.Run("large manifest trims manifest before dropping workspace snapshot", func(t *testing.T) {
		t.Parallel()
		h1 := startWorker(t, "build-manifest-trim", 1)
		h1.initOK(nil, nil)
		// 2,000 bindings pointing to one object with 5 long keys produce a ~55 KiB
		// snapshot (shared ref) and a >5 MiB manifest (> 4 MiB wire frame limit).
		// Trimming the manifest first keeps the snapshot intact across idle eviction.
		done1, blobs := h1.evalSimple(1, `
			const shared = {};
			for (let j = 0; j < 5; j++) {
				shared["k" + j + "_" + "x".repeat(500)] = j;
			}
			for (let i = 0; i < 2000; i++) {
				store("b" + i, shared);
			}
			store("flag", true);
			return workspace.keys().length;
		`)
		if !done1.OK {
			t.Fatalf("cell 1 failed: %+v", done1)
		}
		if done1.CheckpointError != "" || len(done1.WorkspaceSnapshot) == 0 {
			t.Fatalf("snapshot dropped before trimming manifest: checkpoint_error=%q snap_bytes=%d manifest_entries=%d",
				done1.CheckpointError, len(done1.WorkspaceSnapshot), len(done1.Manifest))
		}
		if len(done1.Manifest) >= 2001 {
			t.Fatalf("expected manifest to be trimmed below 2001 entries, got %d", len(done1.Manifest))
		}

		h2 := startWorker(t, "build-manifest-trim", 2)
		h2.initOK(done1.WorkspaceSnapshot, blobs)
		done2, _ := h2.evalSimple(2, `return [load("b0") === load("b1999"), load("flag")];`)
		if !done2.OK || string(done2.Result) != `[true,true]` {
			t.Fatalf("restored cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
		}
	})

	t.Run("cancel arriving while streaming final blob chunk aborts cell_done and omits checkpoint", func(t *testing.T) {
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
		done2, _ := h.evalSimple(2, `return typeof big;`)
		if !done2.OK || string(done2.Result) != `"undefined"` {
			t.Fatalf("post-cancel cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
		}
	})
}

func TestWorker_Round6Fix_CellScopedVarHoistingAcrossBlocksAndLoops(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-var-hoist", 1)
	h.initOK(nil, nil)

	// Cell 1:
	// - fresh self-referencing top-level `var count = (count || 0) + 1`
	// - `var` inside `if`, single-stmt `if`/`else`, `for`, `for..of`, `for..in`, `try`/`catch`
	// - nested `let`/`const` stay local (must NOT leak to cell 2)
	// - `var` inside nested function stays local to that function
	done1, _ := h.evalSimple(1, `
		var count = (count || 0) + 1;
		if (true) {
			var fromIf = 10;
			let localLet = 99;
			const localConst = 88;
		}
		if (false) var skippedBranch = 77;
		else var elseBranch = 5;
		var sum = 0;
		for (var idx = 0; idx < 3; idx++) {
			sum += idx;
		}
		for (var lo = 0, hi = 3; lo < hi; lo++, hi--) {
			sum += hi;
		}
		var everRan = false;
		for (var waiting; waiting === undefined; waiting = 1) {
			everRan = true;
		}
		for (var [dq] = [7]; dq < 8; dq++) {
			sum += dq;
		}
		for (var item of [4, 6]) {
			sum += item;
		}
		for (var { p } of [{ p: 2 }]) {
			sum += p;
		}
		for (var k in { a: 1 }) {
			var lastKey = k;
		}
		function inner() {
			var fnLocal = 123;
			return fnLocal;
		}
		return [count, fromIf, skippedBranch === undefined, elseBranch, idx, item, p, lastKey, everRan, lo, hi, waiting, dq, sum, inner()];
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}
	if string(done1.Result) != `[1,10,true,5,3,6,2,"a",true,2,1,1,8,27,123]` {
		t.Fatalf("cell 1 result = %s, want [1,10,true,5,3,6,2,\"a\",true,2,1,1,8,27,123]", string(done1.Result))
	}

	// Cell 2: all cell-scoped `var` bindings persist, initializer-free `var count;` preserves
	// existing value, and nested `let`/`const`/function-local `var` did not leak.
	done2, _ := h.evalSimple(2, `
		var count;
		var count = (count || 0) + 1;
		return {
			count,
			from_if: fromIf,
			skipped_undef: skippedBranch === undefined && ("skippedBranch" in globalThis.__evener_ws__),
			else_branch: elseBranch,
			idx,
			item,
			p,
			last_key: lastKey,
			ever_ran: everRan,
			lo,
			hi,
			waiting,
			dq,
			sum,
			no_local_let: typeof localLet === "undefined",
			no_local_const: typeof localConst === "undefined",
			no_fn_local: typeof fnLocal === "undefined",
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got struct {
		Count        int    `json:"count"`
		FromIf       int    `json:"from_if"`
		SkippedUndef bool   `json:"skipped_undef"`
		ElseBranch   int    `json:"else_branch"`
		Idx          int    `json:"idx"`
		Item         int    `json:"item"`
		P            int    `json:"p"`
		LastKey      string `json:"last_key"`
		EverRan      bool   `json:"ever_ran"`
		Lo           int    `json:"lo"`
		Hi           int    `json:"hi"`
		Waiting      int    `json:"waiting"`
		Dq           int    `json:"dq"`
		Sum          int    `json:"sum"`
		NoLocalLet   bool   `json:"no_local_let"`
		NoLocalConst bool   `json:"no_local_const"`
		NoFnLocal    bool   `json:"no_fn_local"`
	}
	if err := json.Unmarshal(done2.Result, &got); err != nil {
		t.Fatalf("unmarshal cell 2: %v (%s)", err, string(done2.Result))
	}
	if got.Count != 2 || got.FromIf != 10 || !got.SkippedUndef || got.ElseBranch != 5 ||
		got.Idx != 3 || got.Item != 6 || got.P != 2 || got.LastKey != "a" ||
		!got.EverRan || got.Lo != 2 || got.Hi != 1 || got.Waiting != 1 || got.Dq != 8 || got.Sum != 27 ||
		!got.NoLocalLet || !got.NoLocalConst || !got.NoFnLocal {
		t.Fatalf("cell 2 persisted vars = %+v", got)
	}
}

func TestWorker_Round8Fix_FailedMicrotaskDrainRetiresWorker(t *testing.T) {
	t.Parallel()

	t.Run("cancel with slow rejection cleanup retires worker instead of leaking queued jobs to next cell", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-drain-cancel", 1)
		h.initOK(nil, nil)

		h.send(codemodewire.FrameEvalCell, 1, "c-drain-cancel", codemodewire.EvalCellPayload{
			Code: `
				const p1 = globalThis.__hostCall("tool", "{}");
				p1.catch(() => {
					const end = Date.now() + 200;
					while (Date.now() < end) {}
				});
				const p2 = globalThis.__hostCall("tool", "{}");
				p2.catch(() => {
					globalThis.__leaked = true;
				});
				// Third call acts as a barrier proving both catch handlers are registered.
				const barrier = globalThis.__hostCall("tool", "{}");
				await Promise.all([p1, p2, barrier]);
			`,
		})
		// Wait until all 3 host calls are registered in pendingHostCalls.
		for range 3 {
			f := h.readFrame()
			if f.Type != codemodewire.FrameHostCall {
				t.Fatalf("got frame %q, want host_call", f.Type)
			}
		}

		h.send(codemodewire.FrameCancelCell, 1, "cancel-drain", codemodewire.CancelCellPayload{})
		f := h.readFrame()
		if f.Type != codemodewire.FrameCellDone {
			t.Fatalf("got frame %q, want cell_done", f.Type)
		}
		var done codemodewire.CellDonePayload
		if err := codemodewire.DecodePayload(f, &done); err != nil {
			t.Fatalf("decode cell_done: %v", err)
		}
		if done.OK || done.ErrorCode != codemodewire.ErrCodeInterrupted {
			t.Fatalf("cell 1 done = ok:%v code:%q err:%q, want interrupted failure", done.OK, done.ErrorCode, done.Error)
		}
		if len(done.WorkspaceSnapshot) != 0 || len(done.BlobIDs) != 0 {
			t.Fatalf("retired cancel published checkpoint: snap=%d blobs=%v", len(done.WorkspaceSnapshot), done.BlobIDs)
		}

		// Worker must have retired cleanly rather than staying open for cell 2.
		select {
		case <-h.doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not retire after failed microtask drain on cancel")
		}
	})

	t.Run("success path with slow detached cleanup reports failure omits checkpoint and retires worker", func(t *testing.T) {
		t.Parallel()
		h := startWorker(t, "build-drain-ok", 1)
		h.initOK(nil, nil)

		h.send(codemodewire.FrameEvalCell, 1, "c-drain-ok", codemodewire.EvalCellPayload{
			Code: `
				const saved = "should-not-checkpoint";
				const p1 = globalThis.__hostCall("tool", "{}");
				p1.catch(() => {
					const end = Date.now() + 200;
					while (Date.now() < end) {}
				});
				return "done";
			`,
		})
		var done codemodewire.CellDonePayload
		for {
			f := h.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				continue
			}
			if f.Type == codemodewire.FrameCellDone {
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				break
			}
			t.Fatalf("unexpected frame %q", f.Type)
		}
		if done.OK {
			t.Fatalf("expected OK=false when post-settlement microtask drain fails, got OK=true snap=%d", len(done.WorkspaceSnapshot))
		}
		if len(done.WorkspaceSnapshot) != 0 || len(done.BlobIDs) != 0 {
			t.Fatalf("failed drain published checkpoint: snap=%d blobs=%v", len(done.WorkspaceSnapshot), done.BlobIDs)
		}
		select {
		case <-h.doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not retire after failed microtask drain on success path")
		}
	})
}

func TestWorker_ExitHelperSucceedsEarlyAndSkipsSubsequentStatements(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-exit-helper", 1)
	h.initOK(nil, nil)

	done1, _ := h.evalSimple(1, `
		let after = false;
		const before = "kept";
		exit({ status: "early", count: 3 });
		after = true;
		return "unreachable";
	`)
	if !done1.OK {
		t.Fatalf("cell 1 exit(val) failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}
	var got struct {
		Status string `json:"status"`
		Count  int    `json:"count"`
	}
	if err := json.Unmarshal(done1.Result, &got); err != nil {
		t.Fatalf("unmarshal exit result: %v (%s)", err, string(done1.Result))
	}
	if got.Status != "early" || got.Count != 3 {
		t.Fatalf("exit result = %+v, want {Status:early Count:3}", got)
	}

	// Verify statements after exit() did not run and pre-exit bindings persisted.
	done2, _ := h.evalSimple(2, `return { before, after };`)
	if !done2.OK || string(done2.Result) != `{"before":"kept","after":false}` {
		t.Fatalf("cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
	}

	// Bare exit() succeeds with undefined text result.
	done3, _ := h.evalSimple(3, `exit(); throw new Error("unreachable");`)
	if !done3.OK || done3.ResultText != "undefined" {
		t.Fatalf("cell 3 bare exit = ok:%v result:%s text:%q err:%q", done3.OK, string(done3.Result), done3.ResultText, done3.Error)
	}
}
