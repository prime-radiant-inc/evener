package codeworker_test

import (
	"encoding/json"
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
)

// runSyncCell sends one eval_cell and drives frames until cell_done, letting
// the test reply to each host_call in whatever order it chooses.
func runSyncCell(t *testing.T, h *testHarness, gen uint64, code string, reply func(hcIdx int, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool)) (codemodewire.CellDonePayload, []codemodewire.HostCallPayload) {
	t.Helper()
	h.send(codemodewire.FrameEvalCell, gen, "cell-sync", codemodewire.EvalCellPayload{Code: code})
	var calls []codemodewire.HostCallPayload
	for {
		f := h.readFrame()
		switch f.Type {
		case codemodewire.FrameHostCall:
			var hc codemodewire.HostCallPayload
			if err := codemodewire.DecodePayload(f, &hc); err != nil {
				t.Fatalf("decode host_call: %v", err)
			}
			calls = append(calls, hc)
			if reply != nil {
				if resp, ok := reply(len(calls)-1, hc); ok {
					// Reply as each host_call frame is observed: frame order
					// is response order, which is how tests control
					// interleaving.
					h.send(codemodewire.FrameHostResponse, gen, f.ReqID, resp)
				}
			}
		case codemodewire.FrameCellOutput:
			// Cell output frames are irrelevant to sync-RPC assertions.
		case codemodewire.FrameCellDone:
			if f.CellGen != gen {
				t.Fatalf("cell_done cell_gen = %d, want %d", f.CellGen, gen)
			}
			var done codemodewire.CellDonePayload
			if err := codemodewire.DecodePayload(f, &done); err != nil {
				t.Fatalf("decode cell_done: %v", err)
			}
			return done, calls
		default:
			t.Fatalf("unexpected frame %q during sync cell", f.Type)
		}
	}
}

// TestWorker_HostCallSyncRoundTrip pins the synchronous host-call binding:
// one host_call frame goes out with a fresh hcs_ reqID, and the binding
// returns the raw host response payload as a JSON string the cell can parse.
func TestWorker_HostCallSyncRoundTrip(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	done, calls := runSyncCell(t, h, 1, `
		const env = JSON.parse(__hostCallSync("echo", JSON.stringify({n: 5})));
		return env.ok ? env.result.v : "err:" + env.error.code;
	`, func(hcIdx int, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
		return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":42}`)}, true
	})
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	var got int
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", done.Result, err)
	}
	if got != 42 {
		t.Fatalf("result = %d, want 42", got)
	}
	if len(calls) != 1 || calls[0].Method != "echo" {
		t.Fatalf("host calls = %+v, want one echo call", calls)
	}
	var args map[string]any
	if err := json.Unmarshal(calls[0].Args, &args); err != nil || args["n"] != float64(5) {
		t.Fatalf("host call args = %s, want {n:5}", calls[0].Args)
	}
}

// TestWorker_HostCallSyncDefersInFlightAsyncResponses pins the re-entrancy
// contract: while a sync call blocks the VM goroutine, a host response for a
// DIFFERENT in-flight async host call must neither be delivered (QuickJS is
// inside a host callback) nor dropped. It is deferred and delivered by the
// evalCell loop after the sync call returns.
func TestWorker_HostCallSyncDefersInFlightAsyncResponses(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	done, calls := runSyncCell(t, h, 1, `
		const p = __hostCall("alpha", "{}");
		const env = JSON.parse(__hostCallSync("beta", "{}"));
		const beta = env.ok ? env.result.v : "err:" + env.error.code;
		const alpha = (await p).v;
		return [beta, alpha];
	`, func(hcIdx int, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
		// Reply to the async alpha call before the sync beta call: the sync
		// loop must park alpha's response while waiting for beta's.
		if hc.Method == "alpha" {
			return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":7}`)}, true
		}
		return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":9}`)}, true
	})
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	var got []int
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", done.Result, err)
	}
	if len(got) != 2 || got[0] != 9 || got[1] != 7 {
		t.Fatalf("result = %v, want [9 7] (beta then deferred alpha)", got)
	}
	if len(calls) != 2 || calls[0].Method != "alpha" || calls[1].Method != "beta" {
		t.Fatalf("host calls = %+v, want alpha then beta", calls)
	}
}

// TestWorker_HostCallSyncInsideMicrotaskParksAsyncReplyForPostDrain pins the
// evalCell loop's re-drain: a sync call made inside a microtask continuation
// (inside ExecutePendingJobs) parks an async reply in deferredFrames AFTER the
// loop's top-of-iteration drain already ran. The loop must deliver parked
// replies once ExecutePendingJobs returns — before blocking on the incoming
// channel — or the cell deadlocks with the reply consumed but the promise
// unsettled.
func TestWorker_HostCallSyncInsideMicrotaskParksAsyncReplyForPostDrain(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	// Rescue: if the loop wrongly blocks on <-incoming (nothing more will
	// arrive from the host), a cancel_cell unblocks it so the test fails fast
	// instead of hanging the suite.
	timer := time.AfterFunc(2*time.Second, func() {
		h.send(codemodewire.FrameCancelCell, 1, "", codemodewire.CancelCellPayload{})
	})
	defer timer.Stop()

	done, calls := runSyncCell(t, h, 1, `
		await Promise.resolve();
		const slow = __hostCall("slow", "{}");
		const env = JSON.parse(__hostCallSync("fast", "{}"));
		const fast = env.ok ? env.result.v : "err:" + env.error.code;
		return [fast, (await slow).v];
	`, func(hcIdx int, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
		// Arrival order is frame order: the async slow call's frame goes out
		// before the sync call blocks, so its reply is parked while the sync
		// call waits for its own.
		if hc.Method == "slow" {
			return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":7}`)}, true
		}
		return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":9}`)}, true
	})
	if !done.OK {
		t.Fatalf("cell done = ok:%v code:%q err:%q, want clean completion (a parked async reply was never re-drained after ExecutePendingJobs)", done.OK, done.ErrorCode, done.Error)
	}
	var got []int
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", done.Result, err)
	}
	if len(got) != 2 || got[0] != 9 || got[1] != 7 {
		t.Fatalf("result = %v, want [9 7]", got)
	}
	if len(calls) != 2 || calls[0].Method != "slow" || calls[1].Method != "fast" {
		t.Fatalf("host calls = %+v, want slow then fast", calls)
	}
}

// TestWorker_HostCallSyncErrorEnvelope passes an error host response through
// the sync binding untouched, so bootstrap.js can rebuild a host error with
// its code from the envelope.
func TestWorker_HostCallSyncErrorEnvelope(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	done, _ := runSyncCell(t, h, 1, `
		const env = JSON.parse(__hostCallSync("boom", "{}"));
		return env.ok ? "ok" : env.error.code + "|" + env.error.message;
	`, func(hcIdx int, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
		return codemodewire.HostResponsePayload{
			OK:    false,
			Error: &codemodewire.HostError{Name: "HostError", Code: "ENOENT", Message: "no such file"},
		}, true
	})
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	var got string
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", done.Result, err)
	}
	if got != "ENOENT|no such file" {
		t.Fatalf("result = %q, want ENOENT|no such file", got)
	}
}

// TestWorker_HostCallSyncInterruptedByCancel pins that a cancel_cell arriving
// while a sync call is blocked unblocks it and finishes the cell as
// interrupted, exactly like cancellation of async work.
func TestWorker_HostCallSyncInterruptedByCancel(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell-sync", codemodewire.EvalCellPayload{
		Code: `return JSON.parse(__hostCallSync("stall", "{}")).ok;`,
	})
	hc := h.readFrame()
	if hc.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected host_call, got %q", hc.Type)
	}
	h.send(codemodewire.FrameCancelCell, 1, "", codemodewire.CancelCellPayload{})
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameCellOutput {
			continue
		}
		if f.Type != codemodewire.FrameCellDone {
			t.Fatalf("expected cell_done, got %q", f.Type)
		}
		var done codemodewire.CellDonePayload
		if err := codemodewire.DecodePayload(f, &done); err != nil {
			t.Fatalf("decode cell_done: %v", err)
		}
		if done.OK || done.ErrorCode != codemodewire.ErrCodeInterrupted {
			t.Fatalf("cell_done = ok:%v code:%q, want interrupted", done.OK, done.ErrorCode)
		}
		break
	}
}

// TestWorker_HostCallSyncParkedReplyIsRejectedAfterSettlement pins that a
// parked async reply is never delivered once the cell has settled: this cell
// returns without consuming the parked response, so the async call must be
// rejected by the settled-cell fence — not resolved by a deferred delivery
// after the cell already returned.
func TestWorker_HostCallSyncParkedReplyIsRejectedAfterSettlement(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	done, _ := runSyncCell(t, h, 1, `
		const a = __hostCall("alpha", "{}");
		const env = JSON.parse(__hostCallSync("beta", "{}"));
		a.then(v => store("got", "resolved"), e => store("got", "rejected"));
		return env.ok ? "done" : "err:" + env.error.code;
	`, func(hcIdx int, hc codemodewire.HostCallPayload) (codemodewire.HostResponsePayload, bool) {
		if hc.Method == "alpha" {
			return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":7}`)}, true
		}
		return codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":9}`)}, true
	})
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	var snap struct {
		Bindings [][]json.RawMessage `json:"bindings"`
	}
	if err := json.Unmarshal(done.WorkspaceSnapshot, &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	got := ""
	for _, pair := range snap.Bindings {
		if len(pair) != 2 {
			continue
		}
		var k, v string
		if json.Unmarshal(pair[0], &k) == nil && k == "got" && json.Unmarshal(pair[1], &v) == nil {
			got = v
		}
	}
	if got != "rejected" {
		t.Fatalf("parked async call settled as %q, want rejected (the cell already returned)", got)
	}
}

// TestWorker_HostCallSyncDropsStaleEpochParkedResponses pins that a host
// response carrying the wrong worker epoch is never parked for later
// delivery: only a fresh same-epoch response settles the in-flight call.
func TestWorker_HostCallSyncDropsStaleEpochParkedResponses(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell-sync", codemodewire.EvalCellPayload{
		Code: `
			const a = __hostCall("alpha", "{}");
			const env = JSON.parse(__hostCallSync("beta", "{}"));
			return [env.ok ? 1 : 0, (await a).v];
		`,
	})
	hcAlpha := h.readFrame()
	if hcAlpha.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected host_call, got %q", hcAlpha.Type)
	}
	stale, err := codemodewire.NewFrame(codemodewire.FrameHostResponse, h.epoch+1, 1, hcAlpha.ReqID,
		codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"v":"stale"}`)})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	if err := codemodewire.WriteFrame(h.inW, stale); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	hcBeta := h.readFrame()
	if hcBeta.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected host_call, got %q", hcBeta.Type)
	}
	h.send(codemodewire.FrameHostResponse, 1, hcBeta.ReqID, codemodewire.HostResponsePayload{
		OK: true, Result: json.RawMessage(`{"v":42}`),
	})
	h.send(codemodewire.FrameHostResponse, 1, hcAlpha.ReqID, codemodewire.HostResponsePayload{
		OK: true, Result: json.RawMessage(`{"v":"fresh"}`),
	})
	var done codemodewire.CellDonePayload
	for {
		f := h.readFrame()
		if f.Type == codemodewire.FrameCellOutput {
			continue
		}
		if f.Type != codemodewire.FrameCellDone {
			t.Fatalf("expected cell_done, got %q", f.Type)
		}
		if err := codemodewire.DecodePayload(f, &done); err != nil {
			t.Fatalf("decode cell_done: %v", err)
		}
		break
	}
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	var got []any
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if len(got) != 2 || got[0] != float64(1) || got[1] != "fresh" {
		t.Fatalf("result = %v, want [1 fresh] (the stale-epoch reply must be dropped, the fresh one honored)", got)
	}
}

// TestWorker_HostCallSyncDuringShutdown pins that a shutdown frame unblocks a
// blocked sync call and stops the worker loop. QuickJS is inside the sync
// host callback while it waits, so vm.Interrupt() cannot reach it: only the
// binding consuming the shutdown frame and answering the cell lets the
// worker exit. The hardened evalCell loop then stops without a final
// cell_done (and cell output is fenced off by the shutdown), so the
// observable contract is Run returning nil promptly instead of deadlocking
// on a sync call nobody answers.
func TestWorker_HostCallSyncDuringShutdown(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell-sync", codemodewire.EvalCellPayload{
		Code: `
			const env = JSON.parse(__hostCallSync("stall", "{}"));
			return env.ok ? "ok" : "code:" + env.error.code;
		`,
	})
	hc := h.readFrame()
	if hc.Type != codemodewire.FrameHostCall {
		t.Fatalf("expected host_call, got %q", hc.Type)
	}
	h.send(codemodewire.FrameShutdown, 1, "", codemodewire.ShutdownPayload{})
	select {
	case <-h.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("worker did not exit after shutdown unblocked the sync host call")
	}
	if err := h.waitErr(); err != nil {
		t.Fatalf("worker Run returned %v, want nil after shutdown", err)
	}
}

// TestWorker_HostCallSyncFencedAfterSettlement pins the deadlock guard: a
// settled cell must never emit a new host_call frame from the sync binding
// (nobody would answer it and the VM goroutine would block forever).
func TestWorker_HostCallSyncFencedAfterSettlement(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell-sync", codemodewire.EvalCellPayload{
		Code: `
			Promise.resolve().then(() => { JSON.parse(__hostCallSync("late", "{}")); });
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
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
}

func TestWorker_HostCallSyncDeliversOneParkedReplyPerDrainSoSecondRejectsOnSettle(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	// Start two async reads, attach a success handler to the second that mutates
	// ws.secondResolved, park BOTH async replies behind a sync host call, and
	// return `await r1`. Delivering one parked reply per loop iteration lets `r1`
	// settle the cell before `r2` is delivered, so `r2` rejects at settlement
	// rather than running its success handler.
	h.send(codemodewire.FrameEvalCell, 1, "cell-two-parked", codemodewire.EvalCellPayload{
		Code: `
			secondState = "pending";
			const r1 = __hostCall("read1", "{}");
			const r2 = __hostCall("read2", "{}");
			r2.then(() => { secondState = "resolved"; }, () => { secondState = "rejected"; });
			JSON.parse(__hostCallSync("syncGate", "{}"));
			return await r1;
		`,
	})
	var read1ID, read2ID, syncID string
	for range 3 {
		f := h.readFrame()
		if f.Type != codemodewire.FrameHostCall {
			t.Fatalf("expected host_call, got %q", f.Type)
		}
		var hc codemodewire.HostCallPayload
		if err := codemodewire.DecodePayload(f, &hc); err != nil {
			t.Fatalf("decode host_call: %v", err)
		}
		switch hc.Method {
		case "read1":
			read1ID = f.ReqID
		case "read2":
			read2ID = f.ReqID
		case "syncGate":
			syncID = f.ReqID
		}
	}
	// Both async replies arrive BEFORE syncGate, so both park in deferredFrames.
	h.send(codemodewire.FrameHostResponse, 1, read1ID, codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`"first"`)})
	h.send(codemodewire.FrameHostResponse, 1, read2ID, codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`"second"`)})
	h.send(codemodewire.FrameHostResponse, 1, syncID, codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`"gate"`)})

	doneFrame := h.readFrame()
	if doneFrame.Type != codemodewire.FrameCellDone {
		t.Fatalf("expected cell_done, got %q", doneFrame.Type)
	}
	var done codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(doneFrame, &done); err != nil || !done.OK {
		t.Fatalf("cell 1 failed: err=%v done=%+v", err, done)
	}

	check, _ := h.evalSimple(2, `return secondState;`)
	var state string
	if err := json.Unmarshal(check.Result, &state); err != nil {
		t.Fatalf("decode secondState: %v", err)
	}
	if state != "rejected" {
		t.Fatalf("second parked async call state = %q, want \"rejected\" after first parked reply settled the cell", state)
	}
}

func TestWorker_HostCallSyncEnforcesMaxOutstandingHostCalls(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-sync", 3)
	h.initOK(nil, nil)

	h.send(codemodewire.FrameEvalCell, 1, "cell-sync-limit", codemodewire.EvalCellPayload{
		Code: `
			const ps = [];
			for (let i = 0; i < 32; i++) {
				ps.push(__hostCall("asyncOp", "{}"));
			}
			const syncEnv = JSON.parse(__hostCallSync("sync33", "{}"));
			const settled = await Promise.all(ps);
			return [syncEnv.ok, syncEnv.error ? syncEnv.error.code : "", settled.length];
		`,
	})
	var reqIDs []string
	for range codemodewire.MaxOutstandingHostCalls {
		f := h.readFrame()
		if f.Type != codemodewire.FrameHostCall {
			t.Fatalf("expected async host_call, got %q", f.Type)
		}
		var hc codemodewire.HostCallPayload
		if err := codemodewire.DecodePayload(f, &hc); err != nil {
			t.Fatalf("decode host_call: %v", err)
		}
		if hc.Method != "asyncOp" {
			t.Fatalf("unexpected method %q within first 32 calls", hc.Method)
		}
		reqIDs = append(reqIDs, f.ReqID)
	}
	for _, id := range reqIDs {
		h.send(codemodewire.FrameHostResponse, 1, id, codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`1`)})
	}
	f := h.readFrame()
	if f.Type != codemodewire.FrameCellDone {
		t.Fatalf("sync33 emitted a 33rd frame %q (req_id=%q) instead of returning a limit envelope", f.Type, f.ReqID)
	}
	var done codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(f, &done); err != nil || !done.OK {
		t.Fatalf("cell failed: err=%v done=%+v", err, done)
	}
	var got []any
	if err := json.Unmarshal(done.Result, &got); err != nil || len(got) != 3 {
		t.Fatalf("decode result: err=%v got=%v", err, got)
	}
	if got[0] != false || got[1] != "max_outstanding_host_calls" || got[2] != float64(32) {
		t.Fatalf("result = %v, want [false max_outstanding_host_calls 32]", got)
	}
}
