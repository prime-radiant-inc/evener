package codeworker_test

import (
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
