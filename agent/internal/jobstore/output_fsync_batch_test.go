package jobstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/afero"
)

// outputSyncCensus counts fsync calls by the file they reach, so a test can
// separate the log's barrier, the metadata's, and the parent directory's.
type outputSyncCensus struct {
	afero.Fs
	outputPath string
	metaPath   string
	output     int
	meta       int
	dir        int
}

func (c *outputSyncCensus) Open(name string) (afero.File, error) {
	f, err := c.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return outputSyncCensusFile{File: f, census: c, name: name}, nil
}

func (c *outputSyncCensus) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := c.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return outputSyncCensusFile{File: f, census: c, name: name}, nil
}

type outputSyncCensusFile struct {
	afero.File
	census *outputSyncCensus
	name   string
}

func (f outputSyncCensusFile) Sync() error {
	switch f.name {
	case f.census.outputPath:
		f.census.output++
	case f.census.metaPath, f.census.metaPath + ".tmp":
		f.census.meta++
	default:
		f.census.dir++
	}
	return f.File.Sync()
}

// A command that prints a megabyte reaches Append in 32 KiB chunks. Each chunk
// used to fsync the log, re-hash it, fsync a rewritten metadata file, and fsync
// the parent directory (#6401). The chunks now pay no barriers and do not
// publish the sidecar at all; the job's finish pays one round.
func TestOutputAppendBatchesBarriersToTheFinish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	census := &outputSyncCensus{Fs: afero.NewOsFs(), outputPath: path, metaPath: outputMetaPath(path)}
	store, err := openOutputFs(census, path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off; only Close pays the finish barriers
	afterOpen := *census

	chunk := bytes.Repeat([]byte("x"), 32<<10)
	for range 8 {
		if _, err := store.Append(chunk); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	// The sidecar is published only at the tick, Flush, compaction, or Close,
	// so an append inside the interval pays nothing: no log fsync, no metadata
	// rewrite, and no directory commit.
	afterAppends := *census
	if got := afterAppends; got != (outputSyncCensus{Fs: census.Fs, outputPath: path, metaPath: outputMetaPath(path), output: afterOpen.output, meta: afterOpen.meta, dir: afterOpen.dir}) {
		t.Fatalf("eight 32 KiB appends paid %d log, %d metadata, and %d directory fsyncs; want none until the finish barrier",
			got.output-afterOpen.output, got.meta-afterOpen.meta, got.dir-afterOpen.dir)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	afterClose := *census
	if got := afterClose.output - afterAppends.output; got != 1 {
		t.Fatalf("finish paid %d log fsyncs, want exactly 1", got)
	}
	if got := afterClose.meta - afterAppends.meta; got != 1 {
		t.Fatalf("finish paid %d metadata fsyncs, want exactly 1", got)
	}
	// The finish commits the rename that the appends left uncommitted, so it pays
	// the parent-directory barrier once rather than once per chunk (#6402).
	if got := afterClose.dir - afterAppends.dir; got != 1 {
		t.Fatalf("finish paid %d directory fsyncs, want exactly 1 for the commit", got)
	}
}

// The tick is what bounds how stale a running job's recovery anchor can be: an
// append pays the log barrier once the interval has elapsed, so a long-running
// job's anchor trails its output by at most one interval rather than growing
// unbounded. An append inside the interval pays none.
func TestOutputAppendPaysTheBarrierOnceTheSyncIntervalElapses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	census := &outputSyncCensus{Fs: afero.NewOsFs(), outputPath: path, metaPath: outputMetaPath(path)}
	store, err := openOutputFs(census, path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour
	atOpen := *census
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}()

	if _, err := store.Append([]byte("first\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	afterFirst := *census
	if got := afterFirst.output - atOpen.output; got != 0 {
		t.Fatalf("an append inside the sync interval paid %d log fsyncs, want none", got)
	}

	// Age the anchor past the interval without sleeping: the tick reads
	// lastMetaSync, so moving it back is the interval elapsing.
	store.lastMetaSync = time.Now().Add(-2 * time.Hour)
	if _, err := store.Append([]byte("second\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if got := census.output - afterFirst.output; got != 1 {
		t.Fatalf("an append after the sync interval paid %d log fsyncs, want exactly 1", got)
	}
	// The barrier re-anchors the pace, so the next append owes nothing again.
	reAnchored := *census
	if _, err := store.Append([]byte("third\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if got := census.output - reAnchored.output; got != 0 {
		t.Fatalf("the append after a barrier paid %d log fsyncs, want none", got)
	}
}

// The parent-directory barrier commits a rename, so an append pays none and the
// barrier pays one — once, not once per 32 KiB chunk (#6402).
func TestOutputMetaDirectoryBarrierOnlyOnTheCreatingWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	census := &outputSyncCensus{Fs: afero.NewOsFs(), outputPath: path, metaPath: outputMetaPath(path)}
	store, err := openOutputFs(census, path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off; only Close commits the rename
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}()
	// Open's metadata write is itself a barrier, so it commits its own rename.
	if census.dir != 1 {
		t.Fatalf("open paid %d directory fsyncs, want 1 for its barrier", census.dir)
	}

	for range 2 {
		if _, err := store.Append([]byte("output\n")); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if census.dir != 1 {
		t.Fatalf("appends paid %d directory fsyncs, want none: only a barrier commits the rename", census.dir-1)
	}
}

// Reopening an oversized unpruned file compacts it inside openOutputFsWithSync.
// Compaction already writes, fsyncs, renames, and dir-syncs the final sidecar
// (and removes and dir-syncs the pending journal), so open must not pay a
// second redundant metadata fsync and directory barrier afterwards.
func TestOutputOpenOversizedCompactsWithOneFinalMetadataBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	seed := bytes.Repeat([]byte("z"), 40)
	if err := os.WriteFile(path, seed, 0o644); err != nil {
		t.Fatalf("seed oversized output: %v", err)
	}
	census := &outputSyncCensus{Fs: afero.NewOsFs(), outputPath: path, metaPath: outputMetaPath(path)}
	store, err := openOutputFs(census, path, 16)
	if err != nil {
		t.Fatalf("open oversized output: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	// Expected fsyncs for a compacting open:
	//   output: 1 (old log before pending journal)
	//   meta:   1 (final sidecar tmp; pending journal and tmp log count in default)
	//   dir:    4 (pending journal rename, compacted log rename, final sidecar rename,
	//              pending journal removal) + 1 (pending journal tmp) + 1 (compacted log tmp) = 6 default
	if census.meta != 1 {
		t.Fatalf("compacting open paid %d final metadata fsyncs, want 1", census.meta)
	}
	if census.output != 1 {
		t.Fatalf("compacting open paid %d output log fsyncs, want 1", census.output)
	}
	if census.dir != 6 {
		t.Fatalf("compacting open paid %d pending/rewrite/dir fsyncs, want 6", census.dir)
	}
	if _, err := os.Stat(outputPendingMetaPath(outputMetaPath(path))); !os.IsNotExist(err) {
		t.Fatalf("pending journal remained after compacting open: %v", err)
	}
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata after compacting open: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(seed)) || meta.RetainedStart != int64(len(seed)-16) {
		t.Fatalf("metadata after compacting open = total %d retainedStart %d, want %d/%d",
			meta.TotalBytes, meta.RetainedStart, len(seed), len(seed)-16)
	}
}
