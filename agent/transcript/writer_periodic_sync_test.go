package transcript

import (
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A buffered append fsyncs only once SyncInterval has passed since the last
// sync. The interval is made to elapse by moving lastSync back, so no test
// sleeps, and the fsync is counted at the filesystem rather than inferred from
// the writer's dirty flag.
func TestBufferedAppendFsyncsOnlyOnceTheSyncIntervalHasElapsed(t *testing.T) {
	fs := &syncCountingFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	defer w.Close() //nolint:errcheck // assertion fixture
	w.SyncInterval = time.Hour
	record := func(text string) {
		t.Helper()
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %q: %v", text, err)
		}
	}

	before := fs.file.syncs
	record("within the interval")
	if got := fs.file.syncs - before; got != 0 {
		t.Fatalf("append within the interval made %d fsyncs, want none", got)
	}

	w.mu.Lock()
	w.lastSync = time.Now().Add(-2 * time.Hour)
	w.mu.Unlock()
	record("after the interval")
	if got := fs.file.syncs - before; got != 1 {
		t.Fatalf("append after the interval made %d fsyncs, want one", got)
	}

	record("right after the sync")
	if got := fs.file.syncs - before; got != 1 {
		t.Fatalf("append right after a sync brought the fsync total to %d, want it to stay at one", got)
	}
}
