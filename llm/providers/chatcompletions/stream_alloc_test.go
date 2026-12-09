package chatcompletions

import (
	"testing"
)

// Bounds are derived from the pre-fix measurement minus the payload copies:
// see the test's doc comment. Calibrated on the pre-fix tree, so the test
// fails there and passes only when the copies are gone.
const (
	streamDoneAllocBound    = 52
	streamChunkedAllocBound = 350
)

// TestStreamEventDataIsNotCopied pins the per-event data path's allocation
// cost. The decoder used to copy every frame's payload into a Go string before
// the [DONE] sentinel compare and then back into []byte for each unmarshal, so
// the hot loop paid two payload copies per chunk and one for the sentinel
// frame. The bounds sit just under the pre-fix cost: restoring any of those
// copies pushes the count over.
//
// Not parallel: testing.AllocsPerRun must not run beside other tests.
func TestStreamEventDataIsNotCopied(t *testing.T) {
	done := []byte("data: [DONE]\n\n")
	var doneErr error
	doneAllocs := testing.AllocsPerRun(20, func() {
		_, doneErr = replayRecordedStream(done, "m")
	})
	if doneErr != nil {
		t.Fatalf("replay [DONE]-only body: %v", doneErr)
	}
	if doneAllocs > streamDoneAllocBound {
		t.Fatalf("[DONE] frame replay allocated %.0f times per run, want at most %d: the sentinel compare must not copy the frame's payload", doneAllocs, streamDoneAllocBound)
	}

	const chunks = 32
	chunked := []byte(benchArgsSSE(chunks))
	var chunkErr error
	chunkAllocs := testing.AllocsPerRun(20, func() {
		_, chunkErr = replayRecordedStream(chunked, "m")
	})
	if chunkErr != nil {
		t.Fatalf("replay %d-chunk body: %v", chunks, chunkErr)
	}
	if chunkAllocs > streamChunkedAllocBound {
		t.Fatalf("%d-chunk replay allocated %.0f times per run, want at most %d: per-chunk handling must not copy the payload on top of the JSON decode itself", chunks, chunkAllocs, streamChunkedAllocBound)
	}
}
