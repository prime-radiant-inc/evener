package acpbridge

import (
	"sync"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// TestStoreMetaWritersLoseEachOthersFields witnesses the missing atomic
// read-modify-write seam over meta.json: recordTitleFallback and settleMeta
// each load, mutate, and save without a shared lock across the cycle, so two
// concurrent writers race load-to-save and the later save erases the earlier
// writer's field. Both fields must survive.
func TestStoreMetaWritersLoseEachOthersFields(t *testing.T) {
	const (
		iterations = 64
		title      = "race title"
	)
	for i := range iterations {
		dir := t.TempDir()
		s := openStore(t, dir)

		// Drive one settled turn so the index starts at a nonzero count. The
		// priming prompt is empty, so the title fallback stays writable.
		first, send, err := s.Begin("m0", "", nil)
		if err != nil || !send {
			t.Fatalf("iteration %d begin first: send=%v err=%v", i, send, err)
		}
		if err := s.Finish(first.TurnID, StatusCompleted, "end_turn"); err != nil {
			t.Fatalf("iteration %d settle first: %v", i, err)
		}
		if meta, err := schema.LoadSessionMeta(dir, "thread"); err != nil || meta.TurnCount != 1 || meta.OriginalPrompt != "" {
			t.Fatalf("iteration %d primed meta: count=%d prompt=%q err=%v", i, meta.TurnCount, meta.OriginalPrompt, err)
		}

		// Admit a second turn without settling it: settleMeta counts every
		// admitted turn, so its computed count is one past the indexed one.
		if _, send, err := s.Begin("m1", "", nil); err != nil || !send {
			t.Fatalf("iteration %d begin second: send=%v err=%v", i, send, err)
		}

		// Release the two writers together. Each loads meta.json before either
		// saves, so one save overwrites the other writer's field.
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.recordTitleFallback(title)
		}()
		go func() {
			defer wg.Done()
			<-start
			s.settleMeta()
		}()
		close(start)
		wg.Wait()

		meta, err := schema.LoadSessionMeta(dir, "thread")
		if err != nil {
			t.Fatalf("iteration %d load meta: %v", i, err)
		}
		if meta.OriginalPrompt != title {
			t.Fatalf("iteration %d title fallback lost: got %q, want %q", i, meta.OriginalPrompt, title)
		}
		if meta.TurnCount != 2 || meta.AcceptedInputTurns != 2 {
			t.Fatalf("iteration %d settle lost: TurnCount=%d AcceptedInputTurns=%d, want 2/2", i, meta.TurnCount, meta.AcceptedInputTurns)
		}
	}
}
