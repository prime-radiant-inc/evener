package codeworker_test

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/codemodewire"
)

// TestWorker_ShutdownFrameInterruptsNonTerminatingLoopAndExitsWorker checks that
// a shutdown frame interrupts an active infinite loop and lets the worker exit.
func TestWorker_ShutdownFrameInterruptsNonTerminatingLoopAndExitsWorker(t *testing.T) {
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
}

// TestWorker_StdinEOFInterruptsNonTerminatingLoopAndExitsWorker checks that
// closing the input pipe interrupts an active infinite loop and lets the worker exit.
func TestWorker_StdinEOFInterruptsNonTerminatingLoopAndExitsWorker(t *testing.T) {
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
}
