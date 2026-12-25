package transcript

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// One Writer shared by several goroutines serializes its own appends: every
// record lands once, whole, in one gapless sequence. This is the writer's own
// lock; several writers on one file are covered separately.
func TestOneWriterSharedByGoroutinesKeepsOneSequence(t *testing.T) {
	// With the long interval no append syncs; with the short one some appends
	// sync while others wait for the lock.
	for name, syncInterval := range map[string]time.Duration{"no syncs": time.Hour, "periodic syncs": 5 * time.Millisecond} {
		t.Run(name, func(t *testing.T) { requireSharedWriterKeepsOneSequence(t, syncInterval) })
	}
}

func requireSharedWriterKeepsOneSequence(t *testing.T, syncInterval time.Duration) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-shared-writer", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	w.SyncInterval = syncInterval

	const goroutines, appendsEach = 8, 25
	var texts []string
	var wg sync.WaitGroup
	for i := range goroutines {
		for j := range appendsEach {
			texts = append(texts, fmt.Sprintf("goroutine %d append %d", i, j))
		}
		wg.Go(func() {
			for j := range appendsEach {
				if _, err := w.Record(steeringTurn(fmt.Sprintf("goroutine %d append %d", i, j)), RecordOptions{Door: DoorBuffered}); err != nil {
					t.Errorf("goroutine %d append %d: %v", i, j, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireOneSequenceInFileOrder(t, path, texts)
}
