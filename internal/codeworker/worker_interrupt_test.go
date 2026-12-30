package codeworker_test

import (
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/internal/testwait"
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
	// TRIPWIRE: FrameShutdown interrupts the active QuickJS loop immediately; the wait budget only fires on hang.
	testwait.Receive(t, "the worker to exit after FrameShutdown", h.doneCh)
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
	// TRIPWIRE: stdin EOF interrupts the active QuickJS loop immediately; the wait budget only fires on hang.
	testwait.Receive(t, "the worker to exit after stdin EOF", h.doneCh)
}
