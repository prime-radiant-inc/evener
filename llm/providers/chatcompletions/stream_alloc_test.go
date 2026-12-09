package chatcompletions

import (
	"testing"
)

// Each bound is one below the count its payload copy adds, so the pins fail
// while that copy exists.
const (
	streamDoneAllocBound    = 52
	streamChunkedAllocBound = 350
)

// TestStreamEventDataIsNotCopied pins the per-event data path's allocation
// cost. The sentinel compare, the chunk unmarshal, and the in-band error
// unmarshal all read the frame's bytes directly, so the hot loop's per-chunk
// and per-sentinel cost is the JSON decode alone. The bounds sit just under
// the cost the payload copies would add: restoring any of those copies pushes
// the count over.
//
// Not parallel: testing.AllocsPerRun must not run beside other tests.
func TestStreamEventDataIsNotCopied(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("race instrumentation adds allocations of its own, so counts under -race do not represent the copy being pinned")
	}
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
