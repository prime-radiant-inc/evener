package jobstore

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkOutputAppend measures the append path with the tick held off. The
// old writer still published on every append regardless of the interval, so
// this benchmark compares the two writers directly. Bound the log's growth with
// -benchtime=200x.
func BenchmarkOutputAppend(b *testing.B) {
	path := filepath.Join(b.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			b.Errorf("close: %v", err)
		}
	}()
	store.metaSyncInterval = time.Hour
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for b.Loop() {
		if _, err := store.Append(chunk); err != nil {
			b.Fatalf("append: %v", err)
		}
	}
}
