package jobstore

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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
		{name: "head truncates to first bytes", capBytes: 1 << 20, chunks: []string{"aaaaaXXXXX"}, read: (*OutputStore).Head, maxBytes: 4, wantData: "aaaa", wantTotal: 10, wantTruncated: true},
		{name: "tail truncates to last bytes", capBytes: 1 << 20, chunks: []string{"aaaaaXXXXX"}, read: (*OutputStore).Tail, maxBytes: 4, wantData: "XXXX", wantTotal: 10, wantTruncated: true},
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
			name: "before destructive prune", content: "old\nnew\n",
			finalMeta:   outputMeta{TotalBytes: int64(len("old\n")), RetainedStart: 0, RetainedSHA256: outputBytesSHA256([]byte("old\n"))},
			pendingMeta: outputMeta{TotalBytes: int64(len("old\nnew\n")), RetainedStart: int64(len("old\n")), RetainedSHA256: outputBytesSHA256([]byte("new\n"))},
			reopenCap:   int64(len("new\n")), wantStatsTotal: int64(len("old\nnew\n")), wantStatsStart: int64(len("old\n")), wantData: "new\n", wantTotal: int64(len("old\nnew\n")),
		},
		{
			name: "final retained exceeds discarded prefix", content: "bcdefg",
			finalMeta:   outputMeta{TotalBytes: int64(len("abcdef")), RetainedStart: int64(len("a")), RetainedSHA256: outputBytesSHA256([]byte("bcdef"))},
			pendingMeta: outputMeta{TotalBytes: int64(len("abcdefg")), RetainedStart: int64(len("ab")), RetainedSHA256: outputBytesSHA256([]byte("cdefg"))},
			reopenCap:   int64(len("cdefg")), wantStatsTotal: int64(len("abcdefg")), wantStatsStart: int64(len("ab")), wantData: "cdefg", wantTotal: int64(len("abcdefg")),
		},
		{
			name: "discarded prefix exceeds final retained", content: "bcdefghijkl",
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

func TestOutputRecoversPendingMetadataBeforeDestructivePrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	retained := []byte("new\n")
	if err := os.WriteFile(path, []byte("old\nnew\n"), 0o644); err != nil {
		t.Fatalf("write unpruned output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len("old\n")),
		RetainedStart:  0,
		RetainedSHA256: outputBytesSHA256([]byte("old\n")),
	}); err != nil {
		t.Fatalf("write stale final metadata: %v", err)
	}
	if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), outputMeta{
		TotalBytes:     int64(len("old\nnew\n")),
		RetainedStart:  int64(len("old\n")),
		RetainedSHA256: outputBytesSHA256(retained),
	}); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("stats with pending metadata before prune: %v", err)
	}
	// The pending compaction keeps only "new\n", so readers already start there.
	if total != int64(len("old\nnew\n")) || visibleStart != int64(len("old\n")) {
		t.Fatalf("stats total=%d visibleStart=%d, want the pending compaction's start", total, visibleStart)
	}

	o, err := OpenOutput(path, int64(len(retained)))
	if err != nil {
		t.Fatalf("reopen with pending metadata before prune: %v", err)
	}
	data, total, truncated, err := o.Tail(1024)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if !bytes.Equal(data, retained) {
		t.Fatalf("tail = %q, want retained output", data)
	}
	if total != int64(len("old\nnew\n")) || !truncated {
		t.Fatalf("total=%d truncated=%v, want pending lifetime and truncated", total, truncated)
	}
}

func TestOutputRecoversPendingMetadataWhenFinalRetainedExceedsDiscardedPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	finalRetained := []byte("bcdef")
	pendingRetained := []byte("cdefg")
	if err := os.WriteFile(path, []byte("bcdefg"), 0o644); err != nil {
		t.Fatalf("write unpruned output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len("abcdef")),
		RetainedStart:  int64(len("a")),
		RetainedSHA256: outputBytesSHA256(finalRetained),
	}); err != nil {
		t.Fatalf("write stale final metadata: %v", err)
	}
	if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), outputMeta{
		TotalBytes:     int64(len("abcdefg")),
		RetainedStart:  int64(len("ab")),
		RetainedSHA256: outputBytesSHA256(pendingRetained),
	}); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("stats with pending metadata before small prune: %v", err)
	}
	if total != int64(len("abcdefg")) || visibleStart != int64(len("ab")) {
		t.Fatalf("stats total=%d visibleStart=%d, want the pending compaction's start", total, visibleStart)
	}

	o, err := OpenOutput(path, int64(len(pendingRetained)))
	if err != nil {
		t.Fatalf("reopen with pending metadata before small prune: %v", err)
	}
	data, total, truncated, err := o.Tail(1024)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if !bytes.Equal(data, pendingRetained) {
		t.Fatalf("tail = %q, want retained output", data)
	}
	if total != int64(len("abcdefg")) || !truncated {
		t.Fatalf("total=%d truncated=%v, want pending lifetime and truncated", total, truncated)
	}
}

func TestOutputRecoversPendingMetadataWhenDiscardedPrefixExceedsFinalRetained(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	finalRetained := []byte("bcdef")
	pendingRetained := []byte("hijkl")
	if err := os.WriteFile(path, []byte("bcdefghijkl"), 0o644); err != nil {
		t.Fatalf("write unpruned output after large append: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len("abcdef")),
		RetainedStart:  int64(len("a")),
		RetainedSHA256: outputBytesSHA256(finalRetained),
	}); err != nil {
		t.Fatalf("write stale final metadata: %v", err)
	}
	if err := writeOutputMetaFile(outputPendingMetaPath(outputMetaPath(path)), outputMeta{
		TotalBytes:     int64(len("abcdefghijkl")),
		RetainedStart:  int64(len("abcdefg")),
		RetainedSHA256: outputBytesSHA256(pendingRetained),
	}); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("stats with pending metadata after large append: %v", err)
	}
	if total != int64(len("abcdefghijkl")) || visibleStart != int64(len("abcdefg")) {
		t.Fatalf("stats total=%d visibleStart=%d, want the pending compaction's start", total, visibleStart)
	}

	o, err := OpenOutput(path, int64(len(pendingRetained)))
	if err != nil {
		t.Fatalf("reopen with pending metadata after large append: %v", err)
	}
	data, total, truncated, err := o.Tail(1024)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if !bytes.Equal(data, pendingRetained) {
		t.Fatalf("tail = %q, want pending retained output", data)
	}
	if total != int64(len("abcdefghijkl")) || !truncated {
		t.Fatalf("total=%d truncated=%v, want pending lifetime and truncated", total, truncated)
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
		{name: "exact content with LF", content: line + "\n", wantLines: []string{line}},
		{name: "exact content with CRLF", content: line + "\r\n", wantLines: []string{line}},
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
