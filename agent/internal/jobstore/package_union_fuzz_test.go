//go:build evenerfuzz

package jobstore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"testing"

	"github.com/spf13/afero"
)

func FuzzJobstorePackageUnion(f *testing.F) {
	f.Add(uint8(0))
	f.Fuzz(func(t *testing.T, _ uint8) {
		jobstorePackageMetadataEdges(t)
		jobstorePackageStoreEdges(t)
		jobstorePackageMatcherEdges(t)
	})
}

func jobstorePackageMetadataEdges(t *testing.T) {
	t.Helper()
	base := afero.NewMemMapFs()
	const output = "/output.log"
	const final = "/output.meta.json"
	const pending = "/output.meta.json.pending"
	mustWrite := func(path string, data []byte) {
		if err := afero.WriteFile(base, path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hash := func(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
	mustWrite(output, []byte("abcdef"))

	want := errors.New("marshal metadata")
	if err := writeOutputMetaFileFsSyncMarshalDir(base, final, outputMeta{}, false, false, func(any) ([]byte, error) { return nil, want }); !errors.Is(err, want) {
		t.Fatalf("marshal error = %v", err)
	}
	if err := writeOutputMetaFileFsSync(&jcpHookFS{Fs: base, wrap: func(f afero.File) afero.File { return &jcpHookFile{File: f, closeErr: jcpInjectedErr} }}, final, outputMeta{}, false); err == nil {
		t.Fatal("close metadata succeeded")
	}

	writeMeta := func(path string, meta outputMeta) {
		if err := writeOutputMetaFileFsSync(base, path, meta, false); err != nil {
			t.Fatal(err)
		}
	}
	writeMeta(pending, outputMeta{TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef"))})
	writeMeta(final, outputMeta{TotalBytes: 6, RetainedStart: 0, RetainedSHA256: hash([]byte("abcdef"))})
	if view, err := readOutputViewForFile(base, final, output, 6); err != nil || view.total != 6 || view.fileStart != 0 {
		t.Fatalf("pending recovery = %d/%d/%v", view.total, view.fileStart, err)
	}

	cases := []struct {
		pending, final outputMeta
		retained       int64
	}{
		{outputMeta{TotalBytes: 3, RetainedStart: 0, RetainedSHA256: "bad"}, outputMeta{}, 6},
		{outputMeta{TotalBytes: 5, RetainedStart: 1, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{}, 6},
		{outputMeta{TotalBytes: 8, RetainedStart: 4, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{}, 6},
		{outputMeta{TotalBytes: 8, RetainedStart: 4, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{TotalBytes: 9, RetainedStart: 0, RetainedSHA256: hash([]byte("abcdef"))}, 6},
		{outputMeta{TotalBytes: 6, RetainedStart: 0, RetainedSHA256: "bad"}, outputMeta{}, 6},
		{outputMeta{TotalBytes: 7, RetainedStart: 0, RetainedSHA256: hash([]byte("abcdef"))}, outputMeta{}, 6},
	}
	for _, tc := range cases {
		_ = base.Remove(final)
		_ = base.Remove(pending)
		writeMeta(pending, tc.pending)
		if tc.final.TotalBytes != 0 {
			writeMeta(final, tc.final)
		}
		_, _ = readOutputViewForFile(base, final, output, tc.retained)
	}

	for _, meta := range []outputMeta{
		{TotalBytes: 3, RetainedStart: 0, RetainedSHA256: hash([]byte("abc"))},
		{TotalBytes: 3, RetainedStart: 0, RetainedSHA256: "bad"},
		{TotalBytes: 7, RetainedStart: 0, RetainedSHA256: hash([]byte("abcdef"))},
	} {
		_ = base.Remove(pending)
		writeMeta(final, meta)
		_, _ = readOutputViewForFile(base, final, output, 6)
	}

	fault := &jcpHookFS{Fs: base, openErr: jcpInjectedErr}
	_, _ = readOutputViewForFile(fault, final, output, 6)
	_, _, _ = readValidPendingOutputMeta(fault, pending, final, output, 6)
	_, _, _ = readValidOutputMetaFs(fault, final, output, 6)
	_, _ = outputFileHasSuffixSHA256(fault, output, 0, 1, "")
	_, _ = outputFileHasSuffixSHA256(base, output, 5, 3, "")

	metaCases := []struct {
		pending, final outputMeta
		failAt         int
	}{
		{outputMeta{TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{TotalBytes: 6}, 1},
		{outputMeta{TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{TotalBytes: 1, RetainedStart: 2}, 0},
		{outputMeta{TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{TotalBytes: 6, RetainedSHA256: "bad"}, 0},
		{outputMeta{TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef"))}, outputMeta{TotalBytes: 6, RetainedSHA256: hash([]byte("abcdef"))}, 3},
	}
	for _, tc := range metaCases {
		writeMeta(pending, tc.pending)
		writeMeta(final, tc.final)
		fs := afero.Fs(base)
		if tc.failAt > 0 {
			fs = &jobstorePackageOpenFaultFS{Fs: base, path: output, failAt: tc.failAt}
		}
		_, _ = readOutputViewForFile(fs, final, output, 6)
	}
	writeMeta(pending, outputMeta{TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef"))})
	writeMeta(final, outputMeta{TotalBytes: 6, RetainedSHA256: hash([]byte("abcdef"))})
	_, _ = readOutputViewForFile(&jobstorePackageOpenFaultFS{Fs: base, path: final, failAt: 1}, final, output, 6)
	writeMeta(pending, outputMeta{TotalBytes: 6, RetainedSHA256: hash([]byte("abcdef"))})
	_, _, _ = readValidPendingOutputMeta(&jobstorePackageOpenFaultFS{Fs: base, path: output, failAt: 1}, pending, final, output, 6)
	for _, tc := range []struct {
		meta   outputMeta
		failAt int
	}{
		{outputMeta{TotalBytes: 3, RetainedSHA256: hash([]byte("abc"))}, 1},
		{outputMeta{TotalBytes: 3, RetainedSHA256: hash([]byte("abc"))}, 2},
		{outputMeta{TotalBytes: 6, RetainedSHA256: hash([]byte("abcdef"))}, 1},
	} {
		_ = base.Remove(pending)
		writeMeta(final, tc.meta)
		_, _ = readOutputViewForFile(&jobstorePackageOpenFaultFS{Fs: base, path: output, failAt: tc.failAt}, final, output, 6)
	}

	// Keep the prefix-mismatch arm independent from the fault-sweep state above.
	prefixFS := afero.NewMemMapFs()
	if err := afero.WriteFile(prefixFS, output, []byte("abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeOutputMetaFileFsSync(prefixFS, pending, outputMeta{
		TotalBytes: 6, RetainedStart: 2, RetainedSHA256: hash([]byte("cdef")),
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := writeOutputMetaFileFsSync(prefixFS, final, outputMeta{
		TotalBytes: 6, RetainedStart: 0, RetainedSHA256: hash([]byte("wrong-prefix")),
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := readOutputViewForFile(prefixFS, final, output, 6); err == nil {
		t.Fatal("mismatched final prefix hash was accepted")
	}
	if err := writeOutputMetaFileFsSync(prefixFS, final, outputMeta{
		TotalBytes: 6, RetainedStart: 0, RetainedSHA256: hash([]byte("abcdef")),
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := readOutputViewForFile(&jobstorePackageOpenFaultFS{
		Fs: prefixFS, path: output, failAt: 2,
	}, final, output, 6); err == nil {
		t.Fatal("prefix hash open fault was ignored")
	}
}

func jobstorePackageStoreEdges(t *testing.T) {
	t.Helper()
	const path = "/jobs.jsonl"
	_, _ = (&Store{fs: afero.NewMemMapFs(), path: path, disableSync: true}).LoadEvents()
	terminated := afero.NewMemMapFs()
	_ = afero.WriteFile(terminated, path, []byte("\n"), 0o644)
	_, _ = jobstorePackageEdgeStore(t, terminated, terminated, path).LoadEvents()
	for _, fault := range []jcpHookFS{{openErr: jcpInjectedErr}, {statErr: jcpInjectedErr}} {
		inner := afero.NewMemMapFs()
		fault.Fs = inner
		_, _ = jobstorePackageEdgeStore(t, &fault, inner, path).LoadEvents()
	}
	base := afero.NewMemMapFs()
	_ = afero.WriteFile(base, path, []byte("{}\n"), 0o644)
	for _, fault := range []string{"close", "read"} {
		calls := 0
		fs := &jcpHookFS{Fs: base, wrap: func(f afero.File) afero.File {
			calls++
			if calls != 1 {
				return f
			}
			if fault == "close" {
				return &jcpHookFile{File: f, closeErr: jcpInjectedErr}
			}
			return &jcpHookFile{File: f, readErr: jcpInjectedErr}
		}}
		_, _ = jobstorePackageEdgeStore(t, fs, base, path).LoadEvents()
	}
	for _, wrap := range []func(afero.File) afero.File{
		func(f afero.File) afero.File { return &jcpHookFile{File: f, closeErr: jcpInjectedErr} },
		func(f afero.File) afero.File { return &jcpHookFile{File: f, seekErr: jcpInjectedErr} },
	} {
		_, _ = jobstorePackageEdgeStore(t, &jcpHookFS{Fs: base, wrap: wrap}, base, path).LoadEvents()
	}
	_ = afero.WriteFile(base, path, []byte("{}"), 0o644)
	calls := 0
	fs := &jcpHookFS{Fs: base, wrap: func(f afero.File) afero.File {
		calls++
		if calls == 1 {
			return &jcpHookFile{File: f, readErr: jcpInjectedErr}
		}
		return f
	}}
	_, _ = jobstorePackageEdgeStore(t, fs, base, path).LoadEvents()
	_ = os.ErrNotExist
}

// jobstorePackageEdgeStore builds a store that reads through fs and appends
// through a handle on handleFS, the handle Open leaves every store with.
func jobstorePackageEdgeStore(t *testing.T, fs, handleFS afero.Fs, path string) *Store {
	t.Helper()
	f := jcpOpenAferoFile(t, handleFS, path)
	t.Cleanup(func() { _ = f.Close() })
	return &Store{fs: fs, path: path, f: f, disableSync: true}
}

func jobstorePackageMatcherEdges(t *testing.T) {
	t.Helper()
	m := NewOutputMatcher(regexp.MustCompile("x"))
	m.carry = make([]byte, outputMatchWindowBytes+1)
	_ = m.FeedAt([]byte("x"), int64(len(m.carry))+1)
	_, _ = grepReaderLimit(bufio.NewReaderSize(&jobstorePackageErrReader{}, 1), regexp.MustCompile("x"), 8, 0, 8)
	_, _ = grepReaderLimit(bufio.NewReader(bytes.NewBufferString("xxxx\r")), regexp.MustCompile("x"), 8, 0, 4)
}

type jobstorePackageErrReader struct{}

func (*jobstorePackageErrReader) Read([]byte) (int, error) { return 0, jcpInjectedErr }

type jobstorePackageOpenFaultFS struct {
	afero.Fs
	path          string
	failAt, calls int
}

func (fs *jobstorePackageOpenFaultFS) Open(name string) (afero.File, error) {
	if name == fs.path {
		fs.calls++
		if fs.calls == fs.failAt {
			return nil, jcpInjectedErr
		}
	}
	return fs.Fs.Open(name)
}
