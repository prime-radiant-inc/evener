package jobstore

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/afero"
)

func appendOutput(t *testing.T, o *OutputStore, s string) {
	t.Helper()
	n, err := o.Append([]byte(s))
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if n != len(s) {
		t.Fatalf("append wrote %d bytes, want %d", n, len(s))
	}
}

func newOutput(t *testing.T, capBytes int64, chunks ...string) *OutputStore {
	t.Helper()
	o, err := OpenOutput(filepath.Join(t.TempDir(), "job_A.log"), capBytes)
	return seedOutput(t, o, err, chunks)
}

func newWindowOutput(t *testing.T, capBytes int64, chunks ...string) *OutputStore {
	t.Helper()
	o, err := OpenOutputNoSync(filepath.Join(t.TempDir(), "job.log"), capBytes)
	return seedOutput(t, o, err, chunks)
}

func seedOutput(t *testing.T, o *OutputStore, err error, chunks []string) *OutputStore {
	t.Helper()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	for _, chunk := range chunks {
		appendOutput(t, o, chunk)
	}
	return o
}

func appendFile(path string, s string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	if n, err := f.WriteString(s); err != nil {
		return err
	} else if n != len(s) {
		return io.ErrShortWrite
	}
	return nil
}

// Expose only afero.Fs so MemMapFs can't supply LstatIfPossible.
type nonLstaterFs struct {
	afero.Fs
}

func TestLstatOutputArtifact_NonLstater(t *testing.T) {
	fs := nonLstaterFs{afero.NewMemMapFs()}
	_, err := lstatOutputArtifact(fs, "/some/path")
	if err == nil || !strings.Contains(err.Error(), "non-following lookup unavailable") {
		t.Fatalf("expected non-Lstater error, got %v", err)
	}
}

func TestCreateOutputRefusesEveryExistingArtifactWithoutChangingIt(t *testing.T) {
	const contents = "keep me\n"
	for _, artifact := range []struct {
		name string
		path func(string) string
	}{
		{name: "log", path: func(path string) string { return path }},
		{name: "final metadata", path: outputMetaPath},
		{name: "final metadata temporary", path: func(path string) string { return outputMetaPath(path) + ".tmp" }},
		{name: "pending metadata", path: func(path string) string { return outputPendingMetaPath(outputMetaPath(path)) }},
		{name: "pending metadata temporary", path: func(path string) string { return outputPendingMetaPath(outputMetaPath(path)) + ".tmp" }},
	} {
		t.Run(artifact.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job.log")
			occupied := artifact.path(path)
			if err := os.WriteFile(occupied, []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}

			output, err := CreateOutput(path, 1024)
			if output != nil {
				_ = output.Close()
				t.Fatal("CreateOutput returned an output store for an occupied path")
			}
			if !errors.Is(err, os.ErrExist) {
				t.Fatalf("CreateOutput error = %v, want fs.ErrExist", err)
			}
			got, readErr := os.ReadFile(occupied)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(got) != contents {
				t.Fatalf("occupied artifact changed: %q", got)
			}
		})
	}
}

func TestCreateOutputRefusesDanglingSidecarSymlinksWithoutChangingThem(t *testing.T) {
	for _, artifact := range []struct {
		name string
		path func(string) string
	}{
		{name: "final metadata", path: outputMetaPath},
		{name: "final metadata temporary", path: func(path string) string { return outputMetaPath(path) + ".tmp" }},
		{name: "pending metadata", path: func(path string) string { return outputPendingMetaPath(outputMetaPath(path)) }},
		{name: "pending metadata temporary", path: func(path string) string { return outputPendingMetaPath(outputMetaPath(path)) + ".tmp" }},
	} {
		t.Run(artifact.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "job.log")
			occupied := artifact.path(path)
			target := filepath.Join(dir, "missing-target")
			if err := os.Symlink(target, occupied); err != nil {
				t.Fatal(err)
			}

			output, err := CreateOutput(path, 1024)
			if output != nil {
				_ = output.Close()
				t.Fatal("CreateOutput returned an output store for an occupied path")
			}
			if !errors.Is(err, os.ErrExist) {
				t.Fatalf("CreateOutput error = %v, want fs.ErrExist", err)
			}
			gotTarget, readErr := os.Readlink(occupied)
			if readErr != nil {
				t.Fatalf("read dangling sidecar link: %v", readErr)
			}
			if gotTarget != target {
				t.Fatalf("dangling sidecar target = %q, want %q", gotTarget, target)
			}
			if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("dangling link target was materialized: %v", statErr)
			}
		})
	}
}

type sameIDOutputCreateFS struct {
	afero.Fs
	outputPath string
	ready      chan<- struct{}
	release    <-chan struct{}
}

func (fs *sameIDOutputCreateFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if name == fs.outputPath {
		fs.ready <- struct{}{}
		<-fs.release
	}
	return fs.Fs.OpenFile(name, flag, perm)
}

func (fs *sameIDOutputCreateFS) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	return fs.Fs.(afero.Lstater).LstatIfPossible(name)
}

func TestCreateOutputSerializesSameIDAtExclusiveLogOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	ready := make(chan struct{})
	release := make(chan struct{})
	fs := &sameIDOutputCreateFS{
		Fs:         afero.NewOsFs(),
		outputPath: path,
		ready:      ready,
		release:    release,
	}
	type result struct {
		output *OutputStore
		err    error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			output, err := createOutputFsWithSync(fs, path, 1024, true)
			results <- result{output: output, err: err}
		}()
	}
	<-ready
	<-ready
	close(release)

	successes := 0
	collisions := 0
	for range 2 {
		got := <-results
		switch {
		case got.err == nil:
			successes++
			if got.output == nil {
				t.Fatal("successful creation returned nil output")
			}
			if err := got.output.Close(); err != nil {
				t.Fatalf("close output: %v", err)
			}
		case errors.Is(got.err, os.ErrExist):
			collisions++
		default:
			t.Fatalf("same-ID creation error = %v, want fs.ErrExist", got.err)
		}
	}
	if successes != 1 || collisions != 1 {
		t.Fatalf("same-ID creations = %d successes/%d collisions, want 1/1", successes, collisions)
	}
}

type outputMetadataRenameErrorFS struct {
	afero.Fs
	metaPath string
	err      error
}

func (fs *outputMetadataRenameErrorFS) Rename(oldname, newname string) error {
	if newname == fs.metaPath {
		return fs.err
	}
	return fs.Fs.Rename(oldname, newname)
}

func (fs *outputMetadataRenameErrorFS) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	return fs.Fs.(afero.Lstater).LstatIfPossible(name)
}

func TestCreateOutputMetadataPersistenceFailureRemovesArtifacts(t *testing.T) {
	want := errors.New("metadata rename failed")
	disk := afero.NewOsFs()
	path := filepath.Join(t.TempDir(), "job.log")
	fs := &outputMetadataRenameErrorFS{Fs: disk, metaPath: outputMetaPath(path), err: want}

	output, err := createOutputFsWithSync(fs, path, 1024, true)
	if output != nil {
		_ = output.Close()
		t.Fatal("createOutputFsWithSync returned an output store after metadata failure")
	}
	if !errors.Is(err, want) {
		t.Fatalf("createOutputFsWithSync error = %v, want %v", err, want)
	}
	for _, artifact := range outputArtifactPaths(path) {
		if _, statErr := os.Lstat(artifact); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("output artifact %q remains: %v", artifact, statErr)
		}
	}
}

func TestOutputReadsHeadAndTail(t *testing.T) {
	tests := []struct {
		name          string
		capBytes      int64
		chunks        []string
		read          func(*OutputStore, int) ([]byte, int64, bool, error)
		maxBytes      int
		wantData      string
		wantTotal     int64
		wantTruncated bool
	}{
		{name: "head returns all bytes", capBytes: 1024, chunks: []string{"line1\n", "line2\n"}, read: (*OutputStore).Head, maxBytes: 1024, wantData: "line1\nline2\n", wantTotal: 12},
		{name: "tail returns all bytes", capBytes: 1024, chunks: []string{"line1\n", "line2\n"}, read: (*OutputStore).Tail, maxBytes: 1024, wantData: "line1\nline2\n", wantTotal: 12},
		{
			name: "head truncates to first bytes", capBytes: 1 << 20,
			chunks: []string{"aaaaaXXXXX"}, // 10 bytes
			read:   (*OutputStore).Head, maxBytes: 4, wantData: "aaaa", wantTotal: 10, wantTruncated: true,
		},
		{
			name: "tail truncates to last bytes", capBytes: 1 << 20,
			chunks: []string{"aaaaaXXXXX"}, // 10 bytes
			read:   (*OutputStore).Tail, maxBytes: 4, wantData: "XXXX", wantTotal: 10, wantTruncated: true,
		},
		// Retention pruned the lifetime prefix; Head reads the start of the
		// retained tail (the earliest still-available bytes), and reports the
		// pruning as truncation.
		{name: "head reads pruned tail start not lifetime start", capBytes: 6, chunks: []string{"abcdef", "ghij"}, read: (*OutputStore).Head, maxBytes: 1024, wantData: "efghij", wantTotal: 10, wantTruncated: true},
		{name: "tail enforces cap and reports lifetime bytes", capBytes: 6, chunks: []string{"abcdef", "ghij"}, read: (*OutputStore).Tail, maxBytes: 1024, wantData: "efghij", wantTotal: 10, wantTruncated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOutput(t, tt.capBytes, tt.chunks...)
			data, total, truncated, err := tt.read(o, tt.maxBytes)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if string(data) != tt.wantData {
				t.Errorf("data = %q, want %q", data, tt.wantData)
			}
			if total != tt.wantTotal || truncated != tt.wantTruncated {
				t.Errorf("total=%d truncated=%v, want %d/%v", total, truncated, tt.wantTotal, tt.wantTruncated)
			}
		})
	}
}

func TestOutputHeadAndTailRejectNegativeLimit(t *testing.T) {
	for _, tt := range []struct {
		name string
		read func(*OutputStore, int) ([]byte, int64, bool, error)
	}{
		{name: "head rejects a negative limit", read: (*OutputStore).Head},
		{name: "tail rejects a negative limit", read: (*OutputStore).Tail},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := newOutput(t, 1<<20, "abc")
			_, _, _, err := tt.read(o, -1)
			if !errors.Is(err, ErrInvalidLimit) {
				t.Fatalf("read(-1) err = %v, want ErrInvalidLimit", err)
			}
		})
	}
}

func TestOutputZeroLimitReturnsOnlyMetadata(t *testing.T) {
	for _, tt := range []struct {
		name string
		read func(*OutputStore, int) ([]byte, int64, bool, error)
	}{
		{name: "head returns only metadata", read: (*OutputStore).Head},
		{name: "tail returns only metadata", read: (*OutputStore).Tail},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := newOutput(t, 1<<20)

			data, total, truncated, err := tt.read(o, 0)
			if err != nil {
				t.Fatalf("empty read: %v", err)
			}
			if len(data) != 0 {
				t.Errorf("empty read = %q, want empty data", data)
			}
			if total != 0 || truncated {
				t.Errorf("empty total=%d truncated=%v, want 0/false", total, truncated)
			}

			appendOutput(t, o, "abc")

			data, total, truncated, err = tt.read(o, 0)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(data) != 0 {
				t.Errorf("read = %q, want empty data", data)
			}
			if total != 3 || !truncated {
				t.Errorf("total=%d truncated=%v, want 3/true", total, truncated)
			}
		})
	}
}

func TestWindowBounds(t *testing.T) {
	tests := []struct {
		name                         string
		before, max, total, earliest int64
		wantStart, wantEnd           int64
	}{
		{name: "tail when before is zero", before: 0, max: 4, total: 10, earliest: 0, wantStart: 6, wantEnd: 10},
		{name: "tail when before is negative", before: -5, max: 4, total: 10, earliest: 0, wantStart: 6, wantEnd: 10},
		{name: "page ending mid-log", before: 6, max: 4, total: 10, earliest: 0, wantStart: 2, wantEnd: 6},
		{name: "page clamped to the head", before: 2, max: 4, total: 10, earliest: 0, wantStart: 0, wantEnd: 2},
		{name: "before beyond the end reads the tail", before: 99, max: 4, total: 10, earliest: 0, wantStart: 6, wantEnd: 10},
		{name: "before at the retained head is empty", before: 4, max: 4, total: 10, earliest: 4, wantStart: 4, wantEnd: 4},
		{name: "window never crosses the retained head", before: 8, max: 6, total: 10, earliest: 4, wantStart: 4, wantEnd: 8},
		{name: "empty log", before: 0, max: 4, total: 0, earliest: 0, wantStart: 0, wantEnd: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end := WindowBounds(tt.before, tt.max, tt.total, tt.earliest)
			if start != tt.wantStart || end != tt.wantEnd {
				t.Fatalf("WindowBounds(%d, %d, %d, %d) = [%d, %d), want [%d, %d)",
					tt.before, tt.max, tt.total, tt.earliest, start, end, tt.wantStart, tt.wantEnd)
			}
		})
	}
}

func TestOutputWindowPagesBackwardsThroughTheLog(t *testing.T) {
	o := newOutput(t, 1<<20, "0123456789")

	// beforeBytes <= 0 is the tail, identical to Tail(maxBytes).
	buf, start, end, total, err := o.Window(0, 4)
	if err != nil {
		t.Fatalf("window tail: %v", err)
	}
	if string(buf) != "6789" || start != 6 || end != 10 || total != 10 {
		t.Fatalf("tail window = %q [%d,%d) of %d, want 6789 [6,10) of 10", buf, start, end, total)
	}

	// Paging: each window ends where the previous one began.
	buf, start, end, _, err = o.Window(6, 4)
	if err != nil {
		t.Fatalf("window page: %v", err)
	}
	if string(buf) != "2345" || start != 2 || end != 6 {
		t.Fatalf("page window = %q [%d,%d), want 2345 [2,6)", buf, start, end)
	}

	// The last page is clamped to the head of the log.
	buf, start, end, _, err = o.Window(2, 4)
	if err != nil {
		t.Fatalf("window head page: %v", err)
	}
	if string(buf) != "01" || start != 0 || end != 2 {
		t.Fatalf("head page = %q [%d,%d), want 01 [0,2)", buf, start, end)
	}
}

func TestOutputWindowNeverReadsBeforeTheRetainedHead(t *testing.T) {
	// Lifetime 10, retained "efghij", retainedStart 4.
	o := newOutput(t, 6, "abcdef", "ghij")

	buf, start, end, total, err := o.Window(0, 1024)
	if err != nil {
		t.Fatalf("window tail: %v", err)
	}
	if string(buf) != "efghij" || start != 4 || end != 10 || total != 10 {
		t.Fatalf("tail window = %q [%d,%d) of %d, want efghij [4,10) of 10", buf, start, end, total)
	}

	// A page ending at the retained head is empty: the evicted prefix is gone.
	buf, start, end, _, err = o.Window(4, 1024)
	if err != nil {
		t.Fatalf("window before retained head: %v", err)
	}
	if len(buf) != 0 || start != 4 || end != 4 {
		t.Fatalf("page at retained head = %q [%d,%d), want empty [4,4)", buf, start, end)
	}
}

func TestOutputWindowRealignsAMidRuneCut(t *testing.T) {
	o := newOutput(t, 1<<20, "abécd") // é is 2 bytes: a0 b1 é2-3 c4 d5, total 6

	// The 3-byte tail opens on é's continuation byte; the window shrinks to
	// "cd" and start advances past the dangling byte.
	buf, start, end, total, err := o.Window(0, 3)
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	if string(buf) != "cd" || start != 4 || end != 6 || total != 6 {
		t.Fatalf("window = %q [%d,%d) of %d, want cd [4,6) of 6", buf, start, end, total)
	}
}

func TestOutputStoreWindowNegativeMaxBytes(t *testing.T) {
	o := newWindowOutput(t, 100)
	_, _, _, _, err := o.Window(0, -1)
	if !errors.Is(err, ErrInvalidLimit) {
		t.Fatalf("error = %v, want ErrInvalidLimit", err)
	}
}

func TestOutputStoreWindowStatError(t *testing.T) {
	o := newWindowOutput(t, 100)
	// Remove the underlying file so Stat fails.
	_ = o.fs.Remove(o.path)
	_, _, _, _, err := o.Window(0, 100)
	if err == nil || !strings.Contains(err.Error(), "stat output") {
		t.Fatalf("expected stat error, got %v", err)
	}
}

func TestOutputStoreWindowFaultArms(t *testing.T) {
	setup := func(base afero.Fs) {
		o, err := openOutputFs(base, outputFaultPath, 0)
		if err != nil {
			t.Fatalf("setup open: %v", err)
		}
		if _, err := o.Append([]byte("payload data here")); err != nil {
			t.Fatalf("setup append: %v", err)
		}
		if err := o.Close(); err != nil {
			t.Fatalf("setup close: %v", err)
		}
	}
	errs := faultSweep(t, 48, setup, func(fs afero.Fs) error {
		o, err := openOutputFs(fs, outputFaultPath, 0)
		if err != nil {
			return err
		}
		defer o.Close() //nolint:errcheck
		_, _, _, _, err = o.Window(0, 100)
		return err
	})

	assertArmReached(t, errs, "jobstore: stat output")
	assertArmReached(t, errs, "jobstore: open output")
}

func TestReadWindow_NegativeMaxBytes(t *testing.T) {
	o := newWindowOutput(t, 100)
	_, err := o.ReadWindow(0, -1)
	if !errors.Is(err, ErrInvalidLimit) {
		t.Fatalf("error = %v, want ErrInvalidLimit", err)
	}
}

func TestReadWindow_NegativeOffset(t *testing.T) {
	o := newWindowOutput(t, 100)
	_, err := o.ReadWindow(-1, 10)
	if !errors.Is(err, ErrInvalidOffset) {
		t.Fatalf("error = %v, want ErrInvalidOffset", err)
	}
}

func TestReadWindow_OffsetBeyondTotal(t *testing.T) {
	o := newWindowOutput(t, 100, "hello")
	_, err := o.ReadWindow(100, 10)
	if !errors.Is(err, ErrInvalidOffset) {
		t.Fatalf("error = %v, want ErrInvalidOffset", err)
	}
}

func TestReadWindow_PrunedOffset(t *testing.T) {
	o := newWindowOutput(t, 4, "abcdefgh")
	if o.RetainedStart() == 0 {
		t.Fatalf("expected retainedStart > 0 after prune, got %d", o.RetainedStart())
	}
	_, err := o.ReadWindow(0, 10) // offset 0 is before retainedStart
	if !errors.Is(err, ErrOutputPruned) {
		t.Fatalf("error = %v, want ErrOutputPruned", err)
	}
}

func TestReadWindow_EmptyWindow(t *testing.T) {
	o := newWindowOutput(t, 100, "hello")
	snap, err := o.ReadWindow(5, 10) // offset == total → empty window
	if err != nil {
		t.Fatalf("ReadWindow at EOF: %v", err)
	}
	if len(snap.Content) != 0 {
		t.Errorf("expected empty content, got %d bytes", len(snap.Content))
	}
	if snap.Start != 5 || snap.End != 5 {
		t.Errorf("Start=%d End=%d, want 5/5", snap.Start, snap.End)
	}
}

func TestReadOutputWindowSnapshotLiveUsesLifetimeOffsetsWithoutRuneTrimming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutputNoSync(path, 7)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "abc😀xyz") // lifetime 10, retained bytes begin at offset 3

	got, err := o.ReadWindow(3, 5)
	if err != nil {
		t.Fatalf("ReadWindow: %v", err)
	}
	want := []byte("😀x")
	if !bytes.Equal(got.Content, want) || got.Start != 3 || got.End != 8 || got.TotalBytes != 10 || got.RetainedStart != 3 || !got.Truncated {
		t.Fatalf("window = %+v content=%x, want raw %x at lifetime [3,8)", got, got.Content, want)
	}
}

func TestOutputRetainedStartPartialPersistsAcrossPruneAndSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		output      string
		retention   int64
		wantStart   int64
		wantPartial bool
	}{
		{
			name:        "line aligned",
			output:      "discard\nMATCH\n",
			retention:   int64(len("MATCH\n")),
			wantStart:   int64(len("discard\n")),
			wantPartial: false,
		},
		{
			name:        "mid line",
			output:      "discard\nPARTIAL-MATCH\n",
			retention:   int64(len("MATCH\n")),
			wantStart:   int64(len("discard\nPARTIAL-")),
			wantPartial: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job.log")
			store, err := CreateOutputNoSync(path, tc.retention)
			if err != nil {
				t.Fatalf("CreateOutputNoSync: %v", err)
			}
			appendOutput(t, store, tc.output)
			if got := store.RetainedStart(); got != tc.wantStart {
				t.Fatalf("live retained start = %d, want %d", got, tc.wantStart)
			}
			if got := store.RetainedStartPartial(); got != tc.wantPartial {
				t.Fatalf("live retained partial = %t, want %t", got, tc.wantPartial)
			}
			live, err := store.ReadWindow(tc.wantStart, len("MATCH\n"))
			if err != nil {
				t.Fatalf("live ReadWindow: %v", err)
			}
			if live.RetainedStartPartial != tc.wantPartial {
				t.Fatalf("live snapshot = %+v, want partial=%t", live, tc.wantPartial)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			durable, err := readOutputWindowSnapshotAtPath(path, tc.wantStart, len("MATCH\n"))
			if err != nil {
				t.Fatalf("readOutputWindowSnapshotAtPath: %v", err)
			}
			if durable.RetainedStartPartial != tc.wantPartial {
				t.Fatalf("durable snapshot = %+v, want partial=%t", durable, tc.wantPartial)
			}
		})
	}
}

func TestOutputLegacyMetadataConservativelyMarksPrunedStartPartial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := CreateOutputNoSync(path, int64(len("MATCH\n")))
	if err != nil {
		t.Fatalf("CreateOutputNoSync: %v", err)
	}
	appendOutput(t, store, "discard\nMATCH\n")
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	metaPath := outputMetaPath(path)
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	var legacy map[string]any
	if err := json.Unmarshal(metaBytes, &legacy); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	delete(legacy, "retained_start_partial")
	legacyBytes, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("encode legacy metadata: %v", err)
	}
	if err := os.WriteFile(metaPath, append(legacyBytes, '\n'), 0o644); err != nil {
		t.Fatalf("write legacy metadata: %v", err)
	}

	snapshot, err := readOutputWindowSnapshotAtPath(path, int64(len("discard\n")), len("MATCH\n"))
	if err != nil {
		t.Fatalf("readOutputWindowSnapshotAtPath: %v", err)
	}
	if !snapshot.RetainedStartPartial {
		t.Fatalf("legacy snapshot = %+v, want conservative partial prefix", snapshot)
	}
}

func TestReadOutputWindowSnapshotRunningConcurrentAppendAndPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutputNoSync(path, 128)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "seed\n")

	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		for range 200 {
			if _, err := o.Append([]byte("append-line\n")); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	<-started

	for range 300 {
		offset := o.RetainedStart()
		got, err := o.ReadWindow(offset, 31)
		if errors.Is(err, ErrOutputPruned) {
			continue // pruning advanced between the two independently locked calls
		}
		if err != nil {
			t.Fatalf("ReadWindow: %v", err)
		}
		if got.Start < got.RetainedStart || got.End < got.Start || got.End > got.TotalBytes || int64(len(got.Content)) != got.End-got.Start {
			t.Fatalf("inconsistent live snapshot = %+v", got)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("append: %v", err)
	}
}

func TestOutputLenReportsLifetimeBytes(t *testing.T) {
	o := newOutput(t, 1<<20, "abc", "defg")
	if got := o.Len(); got != 7 {
		t.Fatalf("Len after 7 bytes appended = %d, want 7", got)
	}
}

func TestOutputLenReportsLifetimeBytesAfterPrune(t *testing.T) {
	o := newOutput(t, 6, "abcdef", "ghij")
	// Retention pruned the lifetime prefix to a 6-byte retained tail, but Len
	// reports the lifetime stream length the matcher sees, not the retained size.
	if got := o.Len(); got != 10 {
		t.Fatalf("Len after prune = %d, want lifetime 10 not retained 6", got)
	}
}

func TestOutputCapGrepScansRetainedTailOnly(t *testing.T) {
	o := newOutput(t, int64(len("keep ready\n")), "drop ready\n", "keep ready\n")

	matches, err := o.Grep(regexp.MustCompile(`ready`), 1<<16)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != "keep ready" {
		t.Fatalf("matches = %+v, want retained match only", matches)
	}
	if matches[0].ByteOffset != int64(len("drop ready\n")) {
		t.Fatalf("byte offset = %d, want lifetime offset", matches[0].ByteOffset)
	}
}

func TestOutputPrunedLifetimeSurvivesReopenAndAppend(t *testing.T) {
	o := newOutput(t, int64(len("keep\n")), "drop\n", "keep\n")
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := OpenOutput(o.path, int64(len("keep\n")))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	data, total, truncated, err := reopened.Tail(1024)
	if err != nil {
		t.Fatalf("tail after reopen: %v", err)
	}
	if string(data) != "keep\n" {
		t.Fatalf("tail after reopen = %q, want retained tail", data)
	}
	if total != int64(len("drop\nkeep\n")) || !truncated {
		t.Fatalf("after reopen total=%d truncated=%v, want lifetime 10 and truncated", total, truncated)
	}
	matches, err := reopened.Grep(regexp.MustCompile(`keep`), 1024)
	if err != nil {
		t.Fatalf("grep after reopen: %v", err)
	}
	if len(matches) != 1 || matches[0].ByteOffset != int64(len("drop\n")) {
		t.Fatalf("matches after reopen = %+v, want keep at lifetime offset 5", matches)
	}

	appendOutput(t, reopened, "more\n")
	data, total, truncated, err = reopened.Tail(1024)
	if err != nil {
		t.Fatalf("tail after append: %v", err)
	}
	if string(data) != "more\n" {
		t.Fatalf("tail after append = %q, want newly retained tail", data)
	}
	if total != int64(len("drop\nkeep\nmore\n")) || !truncated {
		t.Fatalf("after append total=%d truncated=%v, want lifetime 15 and truncated", total, truncated)
	}
	matches, err = reopened.Grep(regexp.MustCompile(`more`), 1024)
	if err != nil {
		t.Fatalf("grep after append: %v", err)
	}
	if len(matches) != 1 || matches[0].ByteOffset != int64(len("drop\nkeep\n")) {
		t.Fatalf("matches after append = %+v, want more at lifetime offset 10", matches)
	}
}

func TestOutputRejectsStaleMetadataForPrunedRetainedFile(t *testing.T) {
	o := newOutput(t, int64(len("keep\n")), "drop\n", "keep\n")
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err := os.WriteFile(o.path, []byte("more\n"), 0o644); err != nil {
		t.Fatalf("replace retained output with stale metadata: %v", err)
	}
	if _, err := OpenOutput(o.path, int64(len("keep\n"))); err == nil {
		t.Fatal("reopen with stale sidecar succeeded, want metadata mismatch")
	}
	if _, _, err := OutputFileStats(o.path); err == nil {
		t.Fatal("OutputFileStats with stale sidecar succeeded, want metadata mismatch")
	}
}

// Output is exposed only when a checksum vouches for it. A process-only crash
// can leave bytes in the log that the sidecar never recorded: they were never
// vouched for, so recovery drops them as the lost tail instead of validating
// them. What survives is the recorded window, reported with its own lifetime
// total.
func TestOutputRecoversStaleMetadataAfterInterruptedAppend(t *testing.T) {
	o := newOutput(t, int64(len("keep\n")), "drop\n", "keep\n")
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := appendFile(o.path, "more\n"); err != nil {
		t.Fatalf("append output outside store: %v", err)
	}

	total, retainedStart, err := OutputFileStats(o.path)
	if err != nil {
		t.Fatalf("stats after stale sidecar append: %v", err)
	}
	// The appended bytes are past the recorded window, so they are the lost
	// tail: the recovered job ends where the sidecar's checksum vouched.
	if total != int64(len("drop\nkeep\n")) || retainedStart != int64(len("drop\n")) {
		t.Fatalf("stats total=%d retainedStart=%d, want the recorded window %d/%d",
			total, retainedStart, len("drop\nkeep\n"), len("drop\n"))
	}

	reopened, err := OpenOutput(o.path, int64(len("keep\n")))
	if err != nil {
		t.Fatalf("reopen after stale sidecar append: %v", err)
	}
	data, total, _, err := reopened.Tail(1024)
	if err != nil {
		t.Fatalf("tail after recovery: %v", err)
	}
	if string(data) != "keep\n" {
		t.Fatalf("tail after recovery = %q, want the recorded retained output %q", data, "keep\n")
	}
	if total != int64(len("drop\nkeep\n")) {
		t.Fatalf("tail total=%d, want the recorded lifetime %d", total, len("drop\nkeep\n"))
	}
}

func TestOutputRejectsCorruptPrefixWithStaleMetadataAfterAppend(t *testing.T) {
	o := newOutput(t, int64(len("keep\n")), "drop\n", "keep\n")
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.WriteFile(o.path, []byte("KORRUPT\nmore\n"), 0o644); err != nil {
		t.Fatalf("replace output with corrupt prefix: %v", err)
	}

	if _, _, err := OutputFileStats(o.path); err == nil {
		t.Fatal("OutputFileStats with corrupt retained prefix succeeded, want metadata mismatch")
	}
	if _, err := OpenOutput(o.path, int64(len("keep\nmore\n"))); err == nil {
		t.Fatal("reopen with corrupt retained prefix succeeded, want metadata mismatch")
	}
}

func TestOutputRecoversPendingMetadataWhenFinalSidecarIsStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	retained := []byte("same\n")
	if err := os.WriteFile(path, retained, 0o644); err != nil {
		t.Fatalf("write retained output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len("drop\nsame\n")),
		RetainedStart:  int64(len("drop\n")),
		RetainedSHA256: outputBytesSHA256(retained),
	}); err != nil {
		t.Fatalf("write stale final metadata: %v", err)
	}
	if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), outputMeta{
		TotalBytes:     int64(len("drop\nsame\nsame\n")),
		RetainedStart:  int64(len("drop\nsame\n")),
		RetainedSHA256: outputBytesSHA256(retained),
	}); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}

	o, err := OpenOutput(path, int64(len(retained)))
	if err != nil {
		t.Fatalf("reopen with pending metadata: %v", err)
	}
	data, total, truncated, err := o.Tail(1024)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if !bytes.Equal(data, retained) {
		t.Fatalf("tail = %q, want retained output", data)
	}
	if total != int64(len("drop\nsame\nsame\n")) || !truncated {
		t.Fatalf("total=%d truncated=%v, want recovered lifetime and truncated", total, truncated)
	}
	matches, err := o.Grep(regexp.MustCompile(`same`), 1024)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(matches) != 1 || matches[0].ByteOffset != int64(len("drop\nsame\n")) {
		t.Fatalf("matches = %+v, want recovered lifetime offset", matches)
	}
	if _, err := os.Stat(outputPendingMetaPath(outputMetaPath(path))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending metadata stat err = %v, want removed", err)
	}
}

func TestOutputRecoversPendingMetadataAcrossCompaction(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		finalMeta      outputMeta
		pendingMeta    outputMeta
		reopenCap      int64
		wantStatsTotal int64
		wantStatsStart int64
		wantData       string
		wantTotal      int64
	}{
		{
			// The pending compaction keeps only "new\n", so readers already start there.
			name: "before destructive prune recovers pending metadata", content: "old\nnew\n",
			finalMeta:   outputMeta{TotalBytes: int64(len("old\n")), RetainedStart: 0, RetainedSHA256: outputBytesSHA256([]byte("old\n"))},
			pendingMeta: outputMeta{TotalBytes: int64(len("old\nnew\n")), RetainedStart: int64(len("old\n")), RetainedSHA256: outputBytesSHA256([]byte("new\n"))},
			reopenCap:   int64(len("new\n")), wantStatsTotal: int64(len("old\nnew\n")), wantStatsStart: int64(len("old\n")), wantData: "new\n", wantTotal: int64(len("old\nnew\n")),
		},
		{
			name: "final retained exceeds discarded prefix recovers pending metadata", content: "bcdefg",
			finalMeta:   outputMeta{TotalBytes: int64(len("abcdef")), RetainedStart: int64(len("a")), RetainedSHA256: outputBytesSHA256([]byte("bcdef"))},
			pendingMeta: outputMeta{TotalBytes: int64(len("abcdefg")), RetainedStart: int64(len("ab")), RetainedSHA256: outputBytesSHA256([]byte("cdefg"))},
			reopenCap:   int64(len("cdefg")), wantStatsTotal: int64(len("abcdefg")), wantStatsStart: int64(len("ab")), wantData: "cdefg", wantTotal: int64(len("abcdefg")),
		},
		{
			name: "discarded prefix exceeds final retained recovers pending metadata", content: "bcdefghijkl",
			finalMeta:   outputMeta{TotalBytes: int64(len("abcdef")), RetainedStart: int64(len("a")), RetainedSHA256: outputBytesSHA256([]byte("bcdef"))},
			pendingMeta: outputMeta{TotalBytes: int64(len("abcdefghijkl")), RetainedStart: int64(len("abcdefg")), RetainedSHA256: outputBytesSHA256([]byte("hijkl"))},
			reopenCap:   int64(len("hijkl")), wantStatsTotal: int64(len("abcdefghijkl")), wantStatsStart: int64(len("abcdefg")), wantData: "hijkl", wantTotal: int64(len("abcdefghijkl")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job_A.log")
			if err := os.WriteFile(path, []byte(tt.content), 0o644); err != nil {
				t.Fatalf("write unpruned output: %v", err)
			}
			if err := writeOutputMetaFile(outputMetaPath(path), tt.finalMeta); err != nil {
				t.Fatalf("write stale final metadata: %v", err)
			}
			if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), tt.pendingMeta); err != nil {
				t.Fatalf("write pending metadata: %v", err)
			}

			total, visibleStart, err := OutputFileStats(path)
			if err != nil {
				t.Fatalf("stats with pending metadata: %v", err)
			}
			if total != tt.wantStatsTotal || visibleStart != tt.wantStatsStart {
				t.Fatalf("stats total=%d visibleStart=%d, want %d/%d", total, visibleStart, tt.wantStatsTotal, tt.wantStatsStart)
			}

			o, err := OpenOutput(path, tt.reopenCap)
			if err != nil {
				t.Fatalf("reopen with pending metadata: %v", err)
			}
			data, total, truncated, err := o.Tail(1024)
			if err != nil {
				t.Fatalf("tail: %v", err)
			}
			if !bytes.Equal(data, []byte(tt.wantData)) {
				t.Fatalf("tail = %q, want %q", data, tt.wantData)
			}
			if total != tt.wantTotal || !truncated {
				t.Fatalf("total=%d truncated=%v, want %d/true", total, truncated, tt.wantTotal)
			}
		})
	}
}

func TestOutputRejectsPendingMetadataWithCorruptPrefixBeforeDestructivePrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	retained := []byte("new\n")
	if err := os.WriteFile(path, []byte("BAD\nnew\n"), 0o644); err != nil {
		t.Fatalf("write unpruned output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len("old\n")),
		RetainedStart:  0,
		RetainedSHA256: outputBytesSHA256([]byte("old\n")),
	}); err != nil {
		t.Fatalf("write final metadata: %v", err)
	}
	if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), outputMeta{
		TotalBytes:     int64(len("old\nnew\n")),
		RetainedStart:  int64(len("old\n")),
		RetainedSHA256: outputBytesSHA256(retained),
	}); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}

	if _, _, err := OutputFileStats(path); err == nil {
		t.Fatal("OutputFileStats with corrupt pre-prune prefix succeeded, want metadata mismatch")
	}
	if _, err := OpenOutput(path, int64(len(retained))); err == nil {
		t.Fatal("OpenOutput with corrupt pre-prune prefix succeeded, want metadata mismatch")
	}
}

func TestOutputRejectsCorruptPendingMetadataWithoutFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	retained := []byte("same\n")
	if err := os.WriteFile(path, retained, 0o644); err != nil {
		t.Fatalf("write retained output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len("drop\nsame\n")),
		RetainedStart:  int64(len("drop\n")),
		RetainedSHA256: outputBytesSHA256(retained),
	}); err != nil {
		t.Fatalf("write final metadata: %v", err)
	}
	if err := os.WriteFile(outputPendingMetaPath(outputMetaPath(path)), []byte("{not json}\n"), 0o644); err != nil {
		t.Fatalf("write corrupt pending metadata: %v", err)
	}

	if _, err := OpenOutput(path, int64(len(retained))); err == nil {
		t.Fatal("reopen with corrupt pending metadata succeeded, want error")
	}
	if _, _, err := OutputFileStats(path); err == nil {
		t.Fatal("OutputFileStats with corrupt pending metadata succeeded, want error")
	}
}

func TestWriteOutputMetaFileReplacesReadableMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	retained := []byte("tail\n")
	if err := os.WriteFile(path, retained, 0o644); err != nil {
		t.Fatalf("write retained output: %v", err)
	}
	metaPath := outputMetaPath(path)
	want := outputMeta{
		TotalBytes:     int64(len("drop\n") + len(retained)),
		RetainedStart:  int64(len("drop\n")),
		RetainedSHA256: outputBytesSHA256(retained),
	}
	if err := writeOutputMetaFile(metaPath, want); err != nil {
		t.Fatalf("write output metadata: %v", err)
	}
	if _, err := os.Stat(metaPath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary metadata stat err = %v, want removed", err)
	}
	got, ok, err := readValidOutputMeta(metaPath, path, int64(len(retained)))
	if err != nil {
		t.Fatalf("read output metadata: %v", err)
	}
	if !ok {
		t.Fatal("read output metadata ok=false, want true")
	}
	if got != want {
		t.Fatalf("metadata = %+v, want %+v", got, want)
	}
}

func TestOutputGrepReportsMatchLinesAndByteOffsets(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		pattern    string
		wantLine   string
		wantOffset int64
	}{
		{name: "case-insensitive match reports line and offset", content: "starting\nserver ready\ndone\n", pattern: `(?i)ready`, wantLine: "server ready", wantOffset: int64(len("starting\n"))},
		{name: "CRLF line reports line and offset", content: "a\r\nready\r\n", pattern: `ready`, wantLine: "ready", wantOffset: 3},
		{name: "final line without newline reports line and offset", content: "starting\nalmost ready\nready", pattern: `^ready$`, wantLine: "ready", wantOffset: int64(len("starting\nalmost ready\n"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOutput(t, 1<<20, tt.content)
			matches, err := o.Grep(regexp.MustCompile(tt.pattern), 1<<16)
			if err != nil {
				t.Fatalf("grep: %v", err)
			}
			if len(matches) != 1 || matches[0].Line != tt.wantLine {
				t.Fatalf("matches = %+v", matches)
			}
			if matches[0].ByteOffset != tt.wantOffset {
				t.Errorf("byte offset = %d, want %d", matches[0].ByteOffset, tt.wantOffset)
			}
		})
	}
}

func TestOutputGrepLimitValidationAndBudget(t *testing.T) {
	o := newOutput(t, 1<<20, "prefix\nready-one\nready-two\n")
	re := regexp.MustCompile(`ready`)

	matches, err := o.Grep(re, -1)
	if !errors.Is(err, ErrInvalidLimit) {
		t.Fatalf("grep(-1) err = %v, want ErrInvalidLimit", err)
	}
	if len(matches) != 0 {
		t.Fatalf("grep(-1) matches = %+v, want none", matches)
	}

	matches, err = o.Grep(re, 0)
	if err != nil {
		t.Fatalf("grep(0): %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("grep(0) matches = %+v, want none", matches)
	}

	matches, err = o.Grep(re, len("ready-one")-1)
	if err != nil {
		t.Fatalf("grep small: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("grep small matches = %+v, want none", matches)
	}

	matches, err = o.Grep(re, len("ready-one")+len("ready-two")-1)
	if err != nil {
		t.Fatalf("grep budget: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != "ready-one" {
		t.Fatalf("grep budget matches = %+v, want ready-one only", matches)
	}
}

func TestOutputGrepLimitCapsZeroLengthMatches(t *testing.T) {
	// One append of 100 newlines, not 100 appends: identical on-disk content and
	// the same 100 zero-length-match lines for the cap to clamp, but a single
	// fsync round instead of ~300 (each Append fsyncs the log, re-hashes it, and
	// fsyncs the meta file + parent dir).
	o := newOutput(t, 1<<20, strings.Repeat("\n", 100))
	re := regexp.MustCompile(`^`)

	matches, err := o.GrepLimit(re, 1<<16, 5)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(matches) != 5 {
		t.Fatalf("matches = %d, want cap of 5", len(matches))
	}
}

func TestOutputGrepLimitSkipsOverlongLine(t *testing.T) {
	overlong := strings.Repeat("x", 8192) + "ready\n"
	o := newOutput(t, 1<<20, overlong+"later ready\n")
	re := regexp.MustCompile(`ready`)

	matches, err := o.GrepLimitLineBytes(re, 1024, 10, 64)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != "later ready" {
		t.Fatalf("matches = %+v, want only bounded later line", matches)
	}
	if matches[0].ByteOffset != int64(len(overlong)) {
		t.Fatalf("byte offset = %d, want %d", matches[0].ByteOffset, len(overlong))
	}
}

func TestOutputGrepLimitLineBytesBoundary(t *testing.T) {
	line := strings.Repeat("x", 63) + "ready"
	tests := []struct {
		name      string
		content   string
		wantLines []string
	}{
		{name: "exact content with LF is returned", content: line + "\n", wantLines: []string{line}},
		{name: "exact content with CRLF is returned", content: line + "\r\n", wantLines: []string{line}},
		{name: "content beyond the limit is skipped", content: strings.Repeat("x", 64) + "ready\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOutput(t, 1<<20, tt.content)
			matches, err := o.GrepLimitLineBytes(regexp.MustCompile(`ready$`), 1024, 10, 68)
			if err != nil {
				t.Fatalf("grep: %v", err)
			}
			if len(matches) != len(tt.wantLines) {
				t.Fatalf("matches = %+v, want %d lines", matches, len(tt.wantLines))
			}
			for i, want := range tt.wantLines {
				if matches[i].Line != want {
					t.Fatalf("matches[%d].Line = %q, want %q", i, matches[i].Line, want)
				}
			}
		})
	}
}

func TestOutputGrepLineLimitAllowsExactContentWithFragmentedCRLF(t *testing.T) {
	line := strings.Repeat("x", 63) + "ready"
	r := bufio.NewReaderSize(strings.NewReader(line+"\r\n"), len(line)+1)

	matches, err := grepReaderLimit(r, regexp.MustCompile(`ready$`), 1024, 10, len(line))
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != line {
		t.Fatalf("matches = %+v, want exact-boundary fragmented CRLF line", matches)
	}
}

func TestOutputGrepLineLimitCountsStandaloneTrailingCRAsContent(t *testing.T) {
	line := strings.Repeat("x", 63) + "ready\r"
	matches, err := grepReaderLimit(bufio.NewReader(strings.NewReader(line)), regexp.MustCompile(`ready\r$`), 1024, 10, len(line)-1)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("matches = %+v, want standalone trailing CR counted as over-limit content", matches)
	}
}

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

type tailRewriteCountingFS struct {
	afero.Fs
	output   string
	rewrites atomic.Int64
}

func (fs *tailRewriteCountingFS) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	return fs.Fs.(afero.Lstater).LstatIfPossible(name)
}

func (fs *tailRewriteCountingFS) Rename(oldname, newname string) error {
	if newname == fs.output {
		fs.rewrites.Add(1)
	}
	return fs.Fs.Rename(oldname, newname)
}

// #3808: past the retention cap, every append rewrote and fsynced the whole
// retained tail. Compaction now waits until the file holds twice the cap, so a
// steady writer pays one rewrite per capBytes written, not one per append.
func TestOutputCompactsOncePerCapBytesWrittenPastTheCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_C.log")
	fs := &tailRewriteCountingFS{Fs: afero.NewOsFs(), output: path}
	const capBytes = 1000
	store, err := createOutputFsWithSync(fs, path, capBytes, true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	chunk := []byte(strings.Repeat("x", 99) + "\n")
	const appends = 100 // 10,000 bytes: 9,000 past the cap
	for range appends {
		if _, err := store.Append(chunk); err != nil {
			t.Fatal(err)
		}
	}
	written := int64(appends * len(chunk))
	maxRewrites := (written-capBytes)/capBytes + 1
	if got := fs.rewrites.Load(); got > maxRewrites {
		t.Fatalf("%d tail rewrites for %d bytes past a %d-byte cap, want at most %d (one per cap bytes written)", got, written-capBytes, capBytes, maxRewrites)
	}
}

// Whatever the file holds between compactions, every reader sees exactly the
// last capBytes of output, never anything older.
func TestOutputReadersSeeExactlyTheLastCapBytesBetweenCompactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_D.log")
	const capBytes = 64
	store, err := CreateOutputNoSync(path, capBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var all bytes.Buffer
	for i := range 40 {
		line := fmt.Sprintf("line-%02d\n", i)
		all.WriteString(line)
		if _, err := store.Append([]byte(line)); err != nil {
			t.Fatal(err)
		}
		total := int64(all.Len())
		first := max(total-capBytes, 0)
		want := all.Bytes()[first:]

		if got := store.RetainedStart(); got != first {
			t.Fatalf("after %d bytes: RetainedStart = %d, want %d", total, got, first)
		}
		tail, _, _, err := store.Tail(1 << 20)
		if err != nil || !bytes.Equal(tail, want) {
			t.Fatalf("after %d bytes: Tail = %q, %v; want %q", total, tail, err, want)
		}
		head, _, _, err := store.Head(1 << 20)
		if err != nil || !bytes.Equal(head, want) {
			t.Fatalf("after %d bytes: Head = %q, %v; want %q", total, head, err, want)
		}
		page, err := store.ReadPage(nil, 1<<20)
		if err != nil || page.Start != first || !bytes.Equal(page.Content, want) {
			t.Fatalf("after %d bytes: ReadPage = %+v, %v; want %q from %d", total, page, err, want, first)
		}
		matches, err := store.Grep(regexp.MustCompile("line"), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) == 0 || matches[0].ByteOffset < first {
			t.Fatalf("after %d bytes: Grep's first match at %+v, want none before %d", total, matches, first)
		}
		// The path reader resolves the sidecar, so it sees the log only as of
		// the last publish. Settle the sidecar before comparing them.
		if err := store.Flush(); err != nil {
			t.Fatal(err)
		}
		snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
		if err != nil || snapshot.Start != first || !bytes.Equal(snapshot.Content, want) {
			t.Fatalf("after %d bytes: path page = %+v, %v; want %q from %d", total, snapshot, err, want, first)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 2*capBytes {
		t.Fatalf("file holds %d bytes, want at most twice the %d-byte cap", info.Size(), capBytes)
	}
}

func TestOutputRetainedStartReportsPrunedPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutput(path, 6)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, "abcdef")
	appendOutput(t, o, "ghij")
	if got := o.RetainedStart(); got != 4 {
		t.Fatalf("RetainedStart = %d, want 4 evicted head bytes", got)
	}
}

// TestRemoveOutputArtifactsIsIdempotent pins RemoveOutputArtifacts: it deletes
// the log and its metadata sidecar, and a second call over the now-missing
// artifacts is a clean no-op.
func TestRemoveOutputArtifactsIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutput(path, 1<<20)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, "some output\n")
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Stat(outputMetaPath(path)); err != nil {
		t.Fatalf("expected metadata sidecar present: %v", err)
	}

	if err := RemoveOutputArtifacts(path); err != nil {
		t.Fatalf("RemoveOutputArtifacts: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log stat after remove = %v, want removed", err)
	}
	if _, err := os.Stat(outputMetaPath(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("metadata stat after remove = %v, want removed", err)
	}

	if err := RemoveOutputArtifacts(path); err != nil {
		t.Fatalf("second RemoveOutputArtifacts over missing artifacts = %v, want nil", err)
	}
}

// TestOutputReadsFailAfterUnderlyingFileRemoved pins the stat/open error arms of
// Tail, Head, and Grep: once the backing file is unlinked, each read surfaces
// the filesystem error rather than returning stale bytes.
func TestOutputReadsFailAfterUnderlyingFileRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutput(path, 1<<20)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, "abc\n")
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove backing file: %v", err)
	}

	if _, _, _, err := o.Tail(1024); err == nil {
		t.Fatal("Tail after file removal succeeded, want stat error")
	}
	if _, _, _, err := o.Head(1024); err == nil {
		t.Fatal("Head after file removal succeeded, want stat error")
	}
	if _, err := o.Grep(regexp.MustCompile(`abc`), 1024); err == nil {
		t.Fatal("Grep after file removal succeeded, want open error")
	}
}

// TestOutputFileStatsMissingFileErrors pins the stat-failure arm of the closed
// forensic stats helper.
func TestOutputFileStatsMissingFileErrors(t *testing.T) {
	if _, _, err := OutputFileStats(filepath.Join(t.TempDir(), "nope.log")); err == nil {
		t.Fatal("OutputFileStats on missing file succeeded, want stat error")
	}
}

// TestOutputMetaRejectsNegativeRetainedStart pins the metadata sanity arm: a
// sidecar claiming a negative retained-start is rejected as a mismatch, not
// used to compute a bogus lifetime length.
func TestOutputMetaRejectsNegativeRetainedStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	if err := os.WriteFile(path, []byte("abc"), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     3,
		RetainedStart:  -1,
		RetainedSHA256: outputBytesSHA256([]byte("abc")),
	}); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	if _, _, err := OutputFileStats(path); err == nil {
		t.Fatal("OutputFileStats with negative retained_start succeeded, want mismatch")
	}
}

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

type compactionHandoffCensus struct {
	afero.Fs
	metaPath      string
	journalGone   bool
	dirAfterGone  int
	dirBeforeGone int
}

func (c *compactionHandoffCensus) Remove(name string) error {
	if err := c.Fs.Remove(name); err != nil {
		return err
	}
	if name == outputPendingMetaPath(c.metaPath) {
		c.journalGone = true
	}
	return nil
}

func (c *compactionHandoffCensus) Open(name string) (afero.File, error) {
	f, err := c.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return compactionHandoffFile{File: f, census: c, name: name}, nil
}

func (c *compactionHandoffCensus) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := c.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return compactionHandoffFile{File: f, census: c, name: name}, nil
}

type compactionHandoffFile struct {
	afero.File
	census *compactionHandoffCensus
	name   string
}

func (f compactionHandoffFile) Sync() error {
	if err := f.File.Sync(); err != nil {
		return err
	}
	if f.name != f.census.metaPath && f.name != f.census.metaPath+".tmp" {
		if f.census.journalGone {
			f.census.dirAfterGone++
		} else {
			f.census.dirBeforeGone++
		}
	}
	return nil
}

// A compaction replaces the log and writes a pending journal, then removes the
// journal. If that removal has not reached the disk when a later append's bytes
// do, recovery finds a stale journal describing a tail the expanded file no
// longer ends with, and refuses intact output. So the handoff must be committed
// by a directory barrier before the append returns.
func TestOutputCompactionHandoffIsCommittedBeforeLaterAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	census := &compactionHandoffCensus{Fs: afero.NewOsFs(), metaPath: outputMetaPath(path)}
	store, err := openOutputFs(census, path, 16)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // isolate the compaction's own commit from the tick
	// Twice the cap crosses the compaction threshold.
	if _, err := store.Append(bytes.Repeat([]byte("a"), 40)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if !census.journalGone {
		t.Fatal("no compaction ran: the pending journal was never removed")
	}
	if census.dirAfterGone == 0 {
		t.Fatalf("the pending journal's removal was never committed by a directory barrier (%d barriers before it, 0 after); a crash can restore the stale journal and refuse the surviving output",
			census.dirBeforeGone)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// closeFlushFailFS fails the metadata file's Sync once told to, so a store can
// reach the state where its durability barrier failed.
type closeFlushFailFS struct {
	afero.Fs
	metaPath string
	fail     bool
}

func (f *closeFlushFailFS) Open(name string) (afero.File, error) {
	file, err := f.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return closeFlushFailFile{File: file, fs: f, name: name}, nil
}

func (f *closeFlushFailFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return closeFlushFailFile{File: file, fs: f, name: name}, nil
}

type closeFlushFailFile struct {
	afero.File
	fs   *closeFlushFailFS
	name string
}

func (f closeFlushFailFile) Sync() error {
	if f.fs.fail && (f.name == f.fs.metaPath || f.name == f.fs.metaPath+".tmp") {
		return errors.New("injected metadata sync failure")
	}
	return f.File.Sync()
}

// If the close-time barrier fails, the store must not report the output as
// durable. Flush has to surface the same failure afterwards, so a caller that
// records a terminal byte count cannot succeed against bytes that never
// reached the disk.
func TestOutputFlushReportsAFailedCloseBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	fs := &closeFlushFailFS{Fs: afero.NewOsFs(), metaPath: outputMetaPath(path)}
	store, err := openOutputFs(fs, path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off; the close owes the barrier
	if _, err := store.Append([]byte("output that must be durable\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Append's own metadata write succeeded, so the store holds bytes whose log
	// barrier is still owed. The fault starts now, at the close-time barrier.
	fs.fail = true
	if err := store.Close(); err == nil {
		t.Fatal("close reported success although its metadata barrier failed")
	}
	// The failed barrier must stay retryable and visible.
	if err := store.Flush(); err == nil {
		t.Fatal("Flush reported success after a failed close barrier: a terminal record would name bytes that never reached the disk")
	}
	fs.fail = false
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush after the fault cleared: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close after the fault cleared: %v", err)
	}
}

// After a compaction the store must hold a durable final sidecar bound to the
// compacted log, and it must have no pending journal left. A crash then has
// nothing stale to restore, so recovery cannot refuse the surviving tail.
func TestOutputCompactionLeavesNoStaleSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := openOutputFs(afero.NewOsFs(), path, 16)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := store.Append(bytes.Repeat([]byte("a"), 40)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := os.Stat(outputPendingMetaPath(outputMetaPath(path))); err == nil {
		t.Fatal("a pending journal survived the compaction")
	}
	// The surviving compacted log must read back rather than be refused.
	if _, _, err := OutputFileStats(path); err != nil {
		t.Fatalf("readers refused the compacted log: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A crash between publishing a compaction's journal and replacing the log leaves
// the journal's tail ahead of a log that never grew. The journal must therefore
// only be published once the log holds the bytes it names: otherwise recovery
// sees a pending sidecar describing more than the file has, the journal carries
// no anchor to fall back to, and it refuses output that survived intact.
func TestOutputCompactionJournalIsPublishedOnlyAfterTheLogIsDurable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	census := &compactionJournalOrderCensus{
		Fs:          afero.NewOsFs(),
		journalPath: outputPendingMetaPath(outputMetaPath(path)),
		outputPath:  path,
	}
	store, err := openOutputFs(census, path, 8)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour
	// The store's own open pays one barrier; what this test measures is the
	// ordering inside the append that publishes the journal.
	census.logSynced = false

	// Enough to cross the twice-the-cap compaction threshold and publish a journal.
	if _, err := store.Append(bytes.Repeat([]byte("a"), 24)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if !census.sawJournal {
		t.Fatal("the append did not publish a compaction journal; the test did not reach the handoff")
	}
	if census.journalBeforeLogSync {
		t.Fatal("the compaction journal was published before the log was synced: a crash there leaves a journal describing bytes the log does not hold, which recovery refuses")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// compactionJournalOrderCensus records whether the log was synced before the
// compaction journal replaced its name.
type compactionJournalOrderCensus struct {
	afero.Fs
	journalPath          string
	outputPath           string
	sawJournal           bool
	logSynced            bool
	journalBeforeLogSync bool
}

// Rename is the moment the journal becomes visible under its real name.
func (c *compactionJournalOrderCensus) Rename(oldname, newname string) error {
	if newname == c.journalPath {
		c.sawJournal = true
		if !c.logSynced {
			c.journalBeforeLogSync = true
		}
	}
	return c.Fs.Rename(oldname, newname)
}

func (c *compactionJournalOrderCensus) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := c.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	if name == c.outputPath {
		return &logSyncWatcher{File: f, c: c}, nil
	}
	return f, nil
}

type logSyncWatcher struct {
	afero.File
	c *compactionJournalOrderCensus
}

func (w *logSyncWatcher) Sync() error {
	if !w.c.sawJournal {
		w.c.logSynced = true
	}
	return w.File.Sync()
}

func TestOutputAppendHashesOnlyTheBytesItWrites(t *testing.T) {
	const path = "/job_H.log"
	var bytesRead int64
	fs := countingFs{Fs: afero.NewMemMapFs(), bytesRead: &bytesRead}
	if err := afero.WriteFile(fs, path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := openOutputFsNoSync(fs, path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	chunk := []byte(strings.Repeat("x", 99) + "\n")
	before := bytesRead
	for range 50 {
		if _, err := store.Append(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if got := bytesRead - before; got != 0 {
		t.Fatalf("50 appends re-read %d bytes of the output file, want 0", got)
	}
}

// The published checksum always describes the prefix the sidecar names, across
// appends, compactions and a reopen, so durable readers still validate it. An
// append inside the publish interval leaves the sidecar behind the log; its
// checksum must still match the prefix that sidecar describes.
func TestOutputRunningChecksumMatchesTheRetainedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_K.log")
	store, err := CreateOutput(path, 64)
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer
	for i := range 30 {
		line := strings.Repeat(string(rune('a'+i%26)), 9) + "\n"
		all.WriteString(line)
		if _, err := store.Append([]byte(line)); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		assertPublishedChecksumMatchesPrefix(t, path, raw)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOutput(path, 64)
	if err != nil {
		t.Fatalf("reopen validates the running checksum: %v", err)
	}
	if _, err := reopened.Append([]byte("after reopen\n")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertPublishedChecksumMatchesPrefix(t, path, raw)
	_ = reopened.Close()
}

// assertPublishedChecksumMatchesPrefix checks the durable readers' contract:
// the sidecar's checksum covers exactly the retained prefix it describes, and
// never more bytes than the log holds.
func assertPublishedChecksumMatchesPrefix(t *testing.T, path string, raw []byte) {
	t.Helper()
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	described := meta.TotalBytes - meta.RetainedStart
	if described < 0 || described > int64(len(raw)) {
		t.Fatalf("sidecar describes %d retained bytes, but the log holds %d", described, len(raw))
	}
	if meta.RetainedSHA256 != outputBytesSHA256(raw[:described]) {
		t.Fatalf("sidecar checksum does not match the %d-byte retained prefix it describes", described)
	}
}

// shortWriteFile writes only the first half of the next Write and fails it,
// the way a full disk or an interrupted write leaves an append.
type shortWriteFile struct {
	afero.File
	short bool
}

func (f *shortWriteFile) Write(p []byte) (int, error) {
	if !f.short {
		return f.File.Write(p)
	}
	f.short = false
	n, _ := f.File.Write(p[:len(p)/2])
	return n, errors.New("short write")
}

// The running checksum follows the bytes that reached the file, not the bytes
// an append was asked to write.
func TestOutputRunningChecksumFollowsAShortWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_S.log")
	store, err := CreateOutputNoSync(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.f = &shortWriteFile{File: store.f, short: true}
	if n, err := store.Append([]byte("abcdef")); err == nil || n != 3 {
		t.Fatalf("short Append = %d, %v; want 3 and an error", n, err)
	}
	if _, err := store.Append([]byte("ghi\n")); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || string(raw) != "abcghi\n" || meta.RetainedSHA256 != outputBytesSHA256(raw) {
		t.Fatalf("after a short write the file is %q and its checksum matches=%v (%v)", raw, meta.RetainedSHA256 == outputBytesSHA256(raw), err)
	}
}

func openAlignStore(t *testing.T, content string, capBytes int64) *OutputStore {
	t.Helper()
	o, err := OpenOutputNoSync(filepath.Join(t.TempDir(), "job_align.log"), capBytes)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, content)
	return o
}

// The retention cap evicts whole runes: the retained file's FIRST byte is the
// file's own, and read-time alignment deliberately does not paper over it, so
// the pruner must not leave the cut inside a rune.
func TestOutputStorePruneCutsOnRuneBoundary(t *testing.T) {
	// Two 4-byte emoji under a 6-byte cap: the raw cut lands 2 bytes into the
	// first one, so the retained file would open on a continuation byte. The
	// filler takes the file past twice the cap, where compaction runs.
	path := filepath.Join(t.TempDir(), "job_prune.log")
	o, err := OpenOutputNoSync(path, 6)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = o.Close() }()
	appendOutput(t, o, "aaaaa😀😀")

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pruned file: %v", err)
	}
	if !utf8.Valid(raw) {
		t.Fatalf("pruned file is not valid UTF-8: %x", raw)
	}
	if string(raw) != "😀" {
		t.Fatalf("pruned file = %x, want %x", raw, "😀")
	}
	// The evicted bytes stay accounted for: retainedStart names the lifetime
	// offset of the file's first byte, so it plus the file's size is the total.
	if start, total := o.RetainedStart(), o.Len(); start != 9 || start+int64(len(raw)) != total {
		t.Fatalf("retainedStart = %d with total %d over %d retained bytes, want 9", start, total, len(raw))
	}
}

// Reopening an oversized file prunes it to the cap the same way, and the same
// rune boundary applies: the cut is the store's, not the file's.
func TestOutputStorePruneOnOpenCutsOnRuneBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_reopen.log")
	if err := os.WriteFile(path, []byte("aaaaa😀😀"), 0o644); err != nil {
		t.Fatalf("write oversized file: %v", err)
	}
	o, err := OpenOutputNoSync(path, 6)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = o.Close() }()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pruned file: %v", err)
	}
	if string(raw) != "😀" {
		t.Fatalf("pruned file = %x, want %x", raw, "😀")
	}
	if start := o.RetainedStart(); start != 9 {
		t.Fatalf("retainedStart = %d, want 9", start)
	}
}

// The pruner drops only the bytes its own cut orphaned. Output that is not
// UTF-8 keeps everything past the three bytes a 4-byte rune could account for,
// and a cap that lands on a rune boundary retains the cap exactly. Each case
// leads with filler that takes the file past twice the cap, where compaction
// runs.
func TestOutputStorePruneKeepsInvalidUTF8(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
		cap     int64
		want    []byte
	}{
		{
			name:    "cut already on a boundary",
			content: []byte("a😀😀"),
			cap:     4,
			want:    []byte("😀"),
		},
		{
			name:    "continuation run longer than a rune keeps the rest",
			content: []byte{'a', 'a', 'a', 'a', 'a', 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
			cap:     6,
			want:    []byte{0x80, 0x80, 0x80},
		},
		{
			name:    "invalid lead byte at the cut",
			content: []byte{'x', 'x', 'a', 'b', 0xFF, 0xFE, 'c'},
			cap:     3,
			want:    []byte{0xFF, 0xFE, 'c'},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job_prune.log")
			o, err := OpenOutputNoSync(path, tc.cap)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = o.Close() }()
			appendOutput(t, o, string(tc.content))

			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read pruned file: %v", err)
			}
			if !bytes.Equal(raw, tc.want) {
				t.Fatalf("pruned file = %x, want %x", raw, tc.want)
			}
			if start := o.RetainedStart(); start+int64(len(raw)) != o.Len() {
				t.Fatalf("retainedStart %d + %d retained bytes != total %d", start, len(raw), o.Len())
			}
		})
	}
}

// A tail window that lands mid-rune starts on the next rune boundary instead of
// on a UTF-8 continuation byte, so the live jobs panel never opens on a
// replacement character. The window SHRINKS to align, never reads further back:
// the panel derives the retained-start caption from the bytes it receives.
func TestOutputStoreTailAlignsMidRuneWindowStart(t *testing.T) {
	// Two 4-byte emoji: a 6-byte window opens 2 bytes into the first one.
	o := openAlignStore(t, "😀😀", 0)

	data, total, truncated, err := o.Tail(6)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if !utf8.Valid(data) {
		t.Fatalf("tail is not valid UTF-8: %x", data)
	}
	if string(data) != "😀" || total != 8 || !truncated {
		t.Fatalf("tail = (%q, %d, %v), want (😀, 8, true)", data, total, truncated)
	}
}

// A window already on a rune boundary is returned whole, and a window narrower
// than the rune it lands in is empty rather than a lone replacement character.
func TestOutputStoreTailWindowEdges(t *testing.T) {
	o := openAlignStore(t, "😀😀", 0)

	data, _, _, err := o.Tail(4)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if string(data) != "😀" {
		t.Fatalf("aligned window = %q, want 😀", data)
	}
	data, total, truncated, err := o.Tail(2)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if len(data) != 0 || total != 8 || !truncated {
		t.Fatalf("narrow window = (%x, %d, %v), want (empty, 8, true)", data, total, truncated)
	}
}

// A head window that ends mid-rune stops at the last whole rune instead of
// trailing orphaned continuation bytes, so a digest of a live job's output never
// closes on a replacement character.
func TestOutputStoreHeadAlignsMidRuneWindowEnd(t *testing.T) {
	// Two 4-byte emoji: a 6-byte window ends 2 bytes into the second one.
	o := openAlignStore(t, "😀😀", 0)

	data, total, truncated, err := o.Head(6)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if !utf8.Valid(data) {
		t.Fatalf("head is not valid UTF-8: %x", data)
	}
	if string(data) != "😀" || total != 8 || !truncated {
		t.Fatalf("head = (%q, %d, %v), want (😀, 8, true)", data, total, truncated)
	}
}

// A head window already on a rune boundary is returned whole, and a window
// narrower than the rune it lands in is empty rather than a lone replacement
// character. A window that covers the whole retained file is never realigned:
// its last byte is the file's own, so an incomplete trailing sequence survives.
func TestOutputStoreHeadWindowEdges(t *testing.T) {
	o := openAlignStore(t, "😀😀", 0)

	data, _, _, err := o.Head(4)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if string(data) != "😀" {
		t.Fatalf("aligned window = %q, want 😀", data)
	}
	data, _, _, err = o.Head(2)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("narrow window = %x, want empty", data)
	}

	partial := []byte{'a', 'b', 0xF0, 0x9F}
	whole := openAlignStore(t, string(partial), 0)
	data, _, truncated, err := whole.Head(10)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if !bytes.Equal(data, partial) || truncated {
		t.Fatalf("whole file = (%x, %v), want (%x, false)", data, truncated, partial)
	}
}

// Output is not required to be UTF-8, and alignment must not censor it. Only the
// window's own cut is realigned, and only continuation bytes are skipped: a whole
// retained file is returned byte for byte even when it opens on continuation
// bytes, and a window opening on an invalid-but-not-continuation byte keeps it.
func TestOutputStoreTailKeepsInvalidUTF8(t *testing.T) {
	tests := []struct {
		name    string
		content []byte
		bytes   int
		want    []byte
	}{
		{
			name:    "whole file, continuation bytes first",
			content: []byte{0x80, 0x81, 0x82, 0x83},
			bytes:   10,
			want:    []byte{0x80, 0x81, 0x82, 0x83},
		},
		{
			name:    "invalid lead byte at the cut",
			content: []byte{'a', 'b', 0xFF, 0xFE, 'c'},
			bytes:   3,
			want:    []byte{0xFF, 0xFE, 'c'},
		},
		{
			name:    "continuation run longer than a rune keeps the rest",
			content: []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
			bytes:   6,
			want:    []byte{0x80, 0x80, 0x80},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := openAlignStore(t, string(tc.content), 0)

			data, _, _, err := o.Tail(tc.bytes)
			if err != nil {
				t.Fatalf("tail: %v", err)
			}
			if !bytes.Equal(data, tc.want) {
				t.Fatalf("tail = %x, want %x", data, tc.want)
			}
		})
	}
}

type dirSyncFS struct {
	afero.Fs
	syncErr error
}

func (fs dirSyncFS) Open(name string) (afero.File, error) {
	f, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return dirSyncFile{File: f, syncErr: fs.syncErr}, nil
}

type dirSyncFile struct {
	afero.File
	syncErr error
}

func (f dirSyncFile) Sync() error { return f.syncErr }

// A filesystem that cannot sync a directory at all must not fail the output
// metadata write whose rename already landed; any other sync failure is real.
func TestSyncParentDirToleratesFilesystemsThatCannotSyncDirectories(t *testing.T) {
	mem := afero.NewMemMapFs()
	if err := mem.MkdirAll("/out", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, unsupported := range []error{syscall.ENOSYS, syscall.ENOTSUP, syscall.EINVAL} {
		fs := dirSyncFS{Fs: mem, syncErr: &os.PathError{Op: "sync", Path: "/out", Err: unsupported}}
		if err := syncParentDir(fs, "/out/job.log"); err != nil {
			t.Errorf("syncParentDir with %v = %v, want nil", unsupported, err)
		}
	}
	fs := dirSyncFS{Fs: mem, syncErr: &os.PathError{Op: "sync", Path: "/out", Err: syscall.EIO}}
	if err := syncParentDir(fs, "/out/job.log"); !errors.Is(err, syscall.EIO) {
		t.Errorf("syncParentDir with EIO = %v, want it to wrap EIO", err)
	}
}

// A directory that cannot be opened is a failure of the barrier, not a
// filesystem that cannot sync directories.
func TestSyncParentDirReportsDirectoryThatCannotBeOpened(t *testing.T) {
	if err := syncParentDir(afero.NewMemMapFs(), "/missing/job.log"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("syncParentDir of a missing directory = %v, want os.ErrNotExist", err)
	}
}

func writeHiddenPrefixOutput(t *testing.T) (path string, visibleStart int64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "job_V.log")
	retained := []byte("old-a\nold-b\nnew-1\nnew-2\n")
	if err := os.WriteFile(path, retained, 0o644); err != nil {
		t.Fatal(err)
	}
	visibleStart = int64(len("old-a\nold-b\n")) + 100
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:          int64(len(retained)) + 100,
		RetainedStart:       100,
		RetainedSHA256:      outputBytesSHA256(retained),
		VisibleStart:        new(visibleStart),
		VisibleStartPartial: new(false),
	}); err != nil {
		t.Fatal(err)
	}
	return path, visibleStart
}

func TestOutputPathReadersNeverReturnBytesBeforeTheVisibleStart(t *testing.T) {
	path, visibleStart := writeHiddenPrefixOutput(t)
	want := []byte("new-1\nnew-2\n")

	for _, fromHead := range []bool{true, false} {
		snapshot, err := readOutputSnapshotAtPath(path, 1024, fromHead)
		if err != nil {
			t.Fatalf("snapshot fromHead=%v: %v", fromHead, err)
		}
		if !bytes.Equal(snapshot.Content, want) || snapshot.RetainedStart != visibleStart || snapshot.RetainedStartPartial || !snapshot.Truncated {
			t.Fatalf("snapshot fromHead=%v = %+v, want content %q from %d", fromHead, snapshot, want, visibleStart)
		}
	}

	page, err := readOutputPageSnapshotAtPath(path, nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if page.Start != visibleStart || !bytes.Equal(page.Content, want) || page.RetainedStart != visibleStart {
		t.Fatalf("latest page = %+v, want %q from %d", page, want, visibleStart)
	}
	before := visibleStart - 1
	if _, err := readOutputPageSnapshotAtPath(path, &before, 1024); !errors.Is(err, ErrOutputPruned) {
		t.Fatalf("page before the visible start: err = %v, want ErrOutputPruned", err)
	}
	if _, err := readOutputWindowSnapshotAtPath(path, visibleStart-1, 1024); !errors.Is(err, ErrOutputPruned) {
		t.Fatalf("window before the visible start: err = %v, want ErrOutputPruned", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fdPage, err := ReadOutputPageSnapshotFromFile(path, f, nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if fdPage.Start != visibleStart || !bytes.Equal(fdPage.Content, want) {
		t.Fatalf("descriptor page = %+v, want %q from %d", fdPage, want, visibleStart)
	}
	fdTail, err := ReadOutputSnapshotFromFile(path, f, 1024, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fdTail.Content, want) || fdTail.RetainedStart != visibleStart {
		t.Fatalf("descriptor tail = %+v, want %q from %d", fdTail, want, visibleStart)
	}
}

func TestOutputStoreOpenedOverAHiddenPrefixReadsOnlyTheVisibleBytes(t *testing.T) {
	path, visibleStart := writeHiddenPrefixOutput(t)
	// No cap, so nothing compacts or moves the visible start on open: the
	// store must honor the visible start its metadata records.
	o, err := OpenOutputNoSync(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	want := []byte("new-1\nnew-2\n")
	if got := o.RetainedStart(); got != visibleStart {
		t.Fatalf("RetainedStart = %d, want %d", got, visibleStart)
	}
	head, _, _, err := o.Head(1024)
	if err != nil || !bytes.Equal(head, want) {
		t.Fatalf("Head = %q, %v; want %q", head, err, want)
	}
	tail, _, _, err := o.Tail(1024)
	if err != nil || !bytes.Equal(tail, want) {
		t.Fatalf("Tail = %q, %v; want %q", tail, err, want)
	}
	page, err := o.ReadPage(nil, 1024)
	if err != nil || page.Start != visibleStart || !bytes.Equal(page.Content, want) {
		t.Fatalf("ReadPage = %+v, %v; want %q from %d", page, err, want, visibleStart)
	}
	matches, err := o.Grep(regexp.MustCompile("old|new"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 2 || matches[0].ByteOffset != visibleStart {
		t.Fatalf("Grep = %+v, want only the two visible lines from %d", matches, visibleStart)
	}
}

// storeOverRaw opens an uncapped store over content, then sets the cap the
// way a store sees it once compaction is deferred: the file can hold more
// than capBytes, and refreshVisibleLocked has to hide the excess.
func storeOverRaw(t *testing.T, content string, capBytes int64) *OutputStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "job_R.log")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err := OpenOutputNoSync(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	o.capBytes = capBytes
	if err := o.refreshVisibleLocked(); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOutputVisibleStartSkipsACutRuneAndReadsTheLineBoundary(t *testing.T) {
	for _, tc := range []struct {
		name        string
		content     string
		capBytes    int64
		wantStart   int64
		wantPartial bool
	}{
		{"after a newline", "aaaa\nbbbb\n", 5, 5, false},
		{"mid line", "aaaa\nbbbb\n", 4, 6, true},
		{"inside a 2-byte rune", "x\né!\n", 3, 4, true},
		{"inside a 3-byte rune", "x\n€!\n", 3, 5, true},
		{"inside a 4-byte rune", "x\n😀!\n", 4, 6, true},
		{"a rune right after a newline", "x\n😀!\n", 6, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := storeOverRaw(t, tc.content, tc.capBytes)
			if o.visibleStart != tc.wantStart || o.visiblePartial != tc.wantPartial {
				t.Fatalf("visible = %d partial=%v, want %d partial=%v", o.visibleStart, o.visiblePartial, tc.wantStart, tc.wantPartial)
			}
			tail, _, _, err := o.Tail(1024)
			if err != nil || string(tail) != tc.content[tc.wantStart:] {
				t.Fatalf("Tail = %q, %v; want %q", tail, err, tc.content[tc.wantStart:])
			}
		})
	}
}

func TestOutputVisibleStartOnlyMovesForwardAndIsRecordedForReaders(t *testing.T) {
	// A cap of 5 cuts "three" after its "t", mid line.
	o := storeOverRaw(t, "one\ntwo\nthree\n", 5)
	if o.visibleStart != 9 || !o.visiblePartial {
		t.Fatalf("visible = %d partial=%v, want 9 partial", o.visibleStart, o.visiblePartial)
	}
	o.capBytes = 100
	if err := o.refreshVisibleLocked(); err != nil {
		t.Fatal(err)
	}
	if o.visibleStart != 9 {
		t.Fatalf("a larger cap moved the visible start back to %d", o.visibleStart)
	}
	if err := o.persistMetaLocked(); err != nil {
		t.Fatal(err)
	}
	page, err := readOutputPageSnapshotAtPath(o.path, nil, 1024)
	if err != nil || page.RetainedStart != 9 || !page.RetainedStartPartial || string(page.Content) != "hree\n" {
		t.Fatalf("path page = %+v, %v; want \"hree\\n\" from 9, partial", page, err)
	}
	reopened, err := OpenOutputNoSync(o.path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.RetainedStart() != 9 || !reopened.RetainedStartPartial() {
		t.Fatalf("reopened visible = %d partial=%v, want 9 partial", reopened.RetainedStart(), reopened.RetainedStartPartial())
	}
}

func TestOutputStoreWindowAndForwardReadsStopAtTheVisibleStart(t *testing.T) {
	o := storeOverRaw(t, "old\n€uro\n", 6)
	// The cap cuts inside "€", so the visible start skips to "uro".
	if o.visibleStart != 7 {
		t.Fatalf("visible = %d, want 7", o.visibleStart)
	}
	buf, start, _, _, err := o.Window(0, 1024)
	if err != nil || start != 7 || string(buf) != "uro\n" {
		t.Fatalf("Window = %q from %d, %v; want \"uro\\n\" from 7", buf, start, err)
	}
	if _, err := o.ReadWindow(6, 10); !errors.Is(err, ErrOutputPruned) {
		t.Fatalf("ReadWindow below the visible start: err = %v, want ErrOutputPruned", err)
	}
	forward, err := o.ReadWindow(7, 10)
	if err != nil || string(forward.Content) != "uro\n" || !forward.Truncated {
		t.Fatalf("ReadWindow = %+v, %v; want \"uro\\n\", truncated", forward, err)
	}
}

func TestOutputFileStatsSeeOnlyTheVisibleBytes(t *testing.T) {
	path, visibleStart := writeHiddenPrefixOutput(t)
	total, firstVisible, err := OutputFileStats(path)
	if err != nil || total != visibleStart+int64(len("new-1\nnew-2\n")) || firstVisible != visibleStart {
		t.Fatalf("OutputFileStats = %d, %d, %v; want first visible %d", total, firstVisible, err, visibleStart)
	}
}

func TestOutputVisibleStartPastTheEndOfTheFileIsAnError(t *testing.T) {
	o := storeOverRaw(t, "abc\n", 0)
	// total claims far more output than the file holds.
	o.total, o.capBytes = 400, 2
	if err := o.refreshVisibleLocked(); err == nil {
		t.Fatal("refreshVisibleLocked over a short file: want an error, not a panic or a guess")
	}
}

func TestOutputSnapshotWindowStaysInsideTheFile(t *testing.T) {
	for _, tc := range []struct {
		name                string
		retained, visibleAt int64
		maxBytes            int
		fromHead            bool
		wantStart, wantSize int64
	}{
		{"visible start past the file", 10, 15, 100, false, 10, 0},
		{"visible start past the file, from head", 10, 15, 100, true, 10, 0},
		{"negative visible offset", 10, -3, 100, true, 0, 10},
		{"tail inside the visible bytes", 10, 4, 3, false, 7, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, size := outputSnapshotWindow(tc.retained, tc.visibleAt, tc.maxBytes, tc.fromHead)
			if start != tc.wantStart || size != tc.wantSize {
				t.Fatalf("window = [%d, +%d), want [%d, +%d)", start, size, tc.wantStart, tc.wantSize)
			}
		})
	}
}

// A compaction staged under a larger cap than the one that hid the old file's
// first bytes must not show them again while it is still pending.
func TestPendingCompactionNeverMovesTheVisibleStartBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_P.log")
	old := []byte("aaaa\nbbbb\ncccc\n")
	if err := os.WriteFile(path, old, 0o644); err != nil {
		t.Fatal(err)
	}
	// Final metadata: the file starts at 0 and readers see only "cccc\n".
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:          int64(len(old)),
		RetainedStart:       0,
		RetainedSHA256:      outputBytesSHA256(old),
		VisibleStart:        new(int64(10)),
		VisibleStartPartial: new(false),
	}); err != nil {
		t.Fatal(err)
	}
	// Pending metadata for a compaction that keeps more: "bbbb\ncccc\n".
	if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), outputMeta{
		TotalBytes:           int64(len(old)),
		RetainedStart:        5,
		RetainedStartPartial: new(false),
		RetainedSHA256:       outputBytesSHA256(old[5:]),
	}); err != nil {
		t.Fatal(err)
	}
	page, err := readOutputPageSnapshotAtPath(path, nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if page.RetainedStart != 10 || string(page.Content) != "cccc\n" {
		t.Fatalf("page during the pending compaction = %+v, want only \"cccc\\n\" from 10", page)
	}
}

func TestOutputReportsAnEmptyLogForAZeroAnchor(t *testing.T) {
	base := afero.NewMemMapFs()
	const log = "/job.log"
	const meta = "/job.log.meta.json"
	if err := afero.WriteFile(base, log, bytes.Repeat([]byte("b"), 18), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeOutputMetaFileFsSync(base, meta, outputMeta{
		TotalBytes:      40,
		RetainedSHA256:  outputBytesSHA256(bytes.Repeat([]byte("a"), 40)),
		DurableFileSize: new(int64(0)),
		DurableSHA256:   outputBytesSHA256(nil),
	}, false); err != nil {
		t.Fatal(err)
	}
	got, ok, err := readValidOutputMetaFs(base, meta, log, 18)
	if err != nil || !ok {
		t.Fatalf("a zero anchor must not refuse the log (it aborts session restore): ok=%v err=%v", ok, err)
	}
	if got.TotalBytes != 0 {
		t.Fatalf("total = %d, want 0: nothing vouched for the 18 surviving bytes", got.TotalBytes)
	}
}

// A lost tail is reported up to the anchor, never past it: bytes beyond the
// anchor were never vouched for, and a torn page can leave arbitrary content
// there.
func TestOutputReportsOnlyTheAnchoredPrefixOfALostTail(t *testing.T) {
	base := afero.NewMemMapFs()
	const log = "/job.log"
	const meta = "/job.log.meta.json"
	vouched := bytes.Repeat([]byte("a"), 40)
	// The anchored 10 bytes survive, followed by 8 bytes nothing verified.
	surviving := append(append([]byte{}, vouched[:10]...), bytes.Repeat([]byte("\x00"), 8)...)
	if err := afero.WriteFile(base, log, surviving, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeOutputMetaFileFsSync(base, meta, outputMeta{
		TotalBytes:      40,
		RetainedSHA256:  outputBytesSHA256(vouched),
		DurableFileSize: new(int64(10)),
		DurableSHA256:   outputBytesSHA256(vouched[:10]),
	}, false); err != nil {
		t.Fatal(err)
	}
	got, ok, err := readValidOutputMetaFs(base, meta, log, int64(len(surviving)))
	if err != nil || !ok {
		t.Fatalf("lost tail with a matching anchor: ok=%v err=%v", ok, err)
	}
	if got.TotalBytes != 10 {
		t.Fatalf("total = %d, want the anchored 10: the 8 surviving bytes were never vouched for", got.TotalBytes)
	}
}

// The tolerance still refuses a log that contradicts its anchor, which is what
// separates a lost tail from replaced output.
func TestOutputRejectsALostTailWhosePrefixDisagreesWithTheAnchor(t *testing.T) {
	base := afero.NewMemMapFs()
	const log = "/job.log"
	const meta = "/job.log.meta.json"
	vouched := bytes.Repeat([]byte("a"), 40)
	if err := afero.WriteFile(base, log, append(bytes.Repeat([]byte("z"), 10), bytes.Repeat([]byte("b"), 8)...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeOutputMetaFileFsSync(base, meta, outputMeta{
		TotalBytes:      40,
		RetainedSHA256:  outputBytesSHA256(vouched),
		DurableFileSize: new(int64(10)),
		DurableSHA256:   outputBytesSHA256(vouched[:10]),
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readValidOutputMetaFs(base, meta, log, 18); err == nil {
		t.Fatal("a log whose first 10 bytes contradict the anchor was accepted as a lost tail")
	}
}

var _ = filepath.Join
