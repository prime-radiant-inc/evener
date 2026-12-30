package execenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGrepEmitLineAllocs pins the per-row rendering cost: a search that emits
// many rows must not pay a format parse for each one. The accumulator is
// warmed and reset per run so only the row's own allocations count.
//
// Not parallel: AllocsPerRun pins GOMAXPROCS to 1.
func TestGrepEmitLineAllocs(t *testing.T) {
	acc, err := newGrepAccum("needle", false, 1<<30, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	run := func() {
		acc.results = acc.results[:0]
		acc.rows = acc.rows[:0]
		acc.retained = 0
		acc.emitLine("dir/file.go", "dir/file.go", false, 41, ":", "needle in this line")
	}
	run() // grow the result buffers outside the measurement
	if allocs := testing.AllocsPerRun(20, run); allocs > 4 {
		t.Fatalf("emitLine allocates %.1f times per row, want <=4 (the row string and the structured row's own fields): the line is being formatted rather than appended", allocs)
	}
}

// TestRenderGrepLine pins the row shape the builder must preserve: an unnamed
// or single-file search numbers the line alone, a named one prefixes the path,
// and a context line uses sep in place of ":".
func TestRenderGrepLine(t *testing.T) {
	cases := []struct {
		name       string
		file       string
		singleFile bool
		line       int
		sep        string
		text       string
		want       string
	}{
		{name: "named content", file: "a/b.go", line: 12, sep: ":", text: "needle", want: "a/b.go:12:needle"},
		{name: "named context", file: "a/b.go", line: 7, sep: "-", text: "near", want: "a/b.go-7-near"},
		{name: "single file", singleFile: true, line: 12, sep: ":", text: "needle", want: "12:needle"},
		{name: "single file context", singleFile: true, line: 1, sep: "-", text: "near", want: "1-near"},
		{name: "large line number", file: "f", line: 123456, sep: ":", text: "", want: "f:123456:"},
	}
	for _, c := range cases {
		if got := renderGrepLine(c.file, c.singleFile, c.line, c.sep, c.text); got != c.want {
			t.Errorf("%s: renderGrepLine = %q, want %q", c.name, got, c.want)
		}
	}
}

// BenchmarkGrepEmitLine prices one emitted row, the unit a result-heavy native
// search pays per match.
func BenchmarkGrepEmitLine(b *testing.B) {
	acc, err := newGrepAccum("needle", false, 1<<30, "content", 0)
	if err != nil {
		b.Fatalf("newGrepAccum: %v", err)
	}
	acc.maxResults = 1 << 30
	b.ReportAllocs()
	for b.Loop() {
		acc.results = acc.results[:0]
		acc.rows = acc.rows[:0]
		acc.retained = 0
		acc.emitLine("dir/file.go", "dir/file.go", false, 41, ":", "needle in this line")
	}
}

// walkFixtureFiles makes a directory of regular files with no matches, so a
// native walk's per-entry cost is the walk itself, not reading match content.
func walkFixtureFiles(tb testing.TB, n int) string {
	tb.Helper()
	root := tb.TempDir()
	for i := range n {
		body := []byte("ordinary line of text\n")
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file%03d.txt", i)), body, 0o644); err != nil {
			tb.Fatalf("write fixture: %v", err)
		}
	}
	return root
}

// BenchmarkNativeGrepWalkManyFiles prices the native walk over many files with
// no sandbox mask. Off the sandbox every file used to pay a filepath.Join for
// an absolute path no check consumed; allocs/op is the pin, since the walk
// charges exactly one such allocation per entry when the join is eager.
func BenchmarkNativeGrepWalkManyFiles(b *testing.B) {
	root := walkFixtureFiles(b, 200)
	env := NewLocalExecutionEnvironment(root)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := env.grepNativeSkippingStructured(ctx, "needle", root, "", false, 10, "content", 0, nil, root); err != nil {
			b.Fatalf("native grep: %v", err)
		}
	}
}

// TestNativeGrepWalkUnmaskedFilesAlloc pins the lazy-join saving: an
// unsandboxed walk over 200 files must not allocate one joined path per file.
// The threshold sits between the eager and lazy counts measured on this tree.
//
// Not parallel: AllocsPerRun pins GOMAXPROCS to 1.
func TestNativeGrepWalkUnmaskedFilesAlloc(t *testing.T) {
	const files = 200
	root := walkFixtureFiles(t, files)
	env := NewLocalExecutionEnvironment(root)
	ctx := context.Background()
	// Count-only is the walk shape where the per-entry join is a visible share:
	// every entry is visited and none is read, so nothing else dominates.
	run := func() {
		if _, err := env.countNativeExcluded(ctx, root, nil); err != nil {
			t.Fatalf("count excluded: %v", err)
		}
	}
	run()
	// Measured on this fixture: 1293 with the eager join, 1092 with the lazy
	// one, so the pin sits between them.
	const maxAllocs = 1150
	if allocs := testing.AllocsPerRun(5, run); allocs > maxAllocs {
		t.Fatalf("count-only walk over %d files allocates %.0f times per call, want <=%d: an unmasked file is paying for an absolute path no check consumes", files, allocs, maxAllocs)
	}
}

// BenchmarkRipgrepBlockOrdering prices sorting ripgrep's per-file blocks: the
// path-segment order must be computed once per block, not per comparison.
func BenchmarkRipgrepBlockOrdering(b *testing.B) {
	var stdout strings.Builder
	for i := range 300 {
		fmt.Fprintf(&stdout, "root/dir%03d/file%03d.go\x0012:needle here\n", i, i)
	}
	raw := stdout.String()
	dir := "root"
	b.ReportAllocs()
	for b.Loop() {
		if got := ripgrepOutputEntries(raw, dir, dir, false, "content"); len(got) != 300 {
			b.Fatalf("entries = %d, want 300", len(got))
		}
	}
}

// BenchmarkGrepFeed measures the native scan's per-file cost: feeding one
// in-memory file walks its lines, and what that walk allocates is the file's
// own bytes only when the implementation copies them.
func BenchmarkGrepFeed(b *testing.B) {
	body := &bytes.Buffer{}
	const lines = 40_000
	for i := range lines {
		if i%997 == 0 {
			fmt.Fprintf(body, "%d:needle hit %d\n", i, i)
			continue
		}
		fmt.Fprintf(body, "%d:plain line with no marker at all\n", i)
	}
	data := body.Bytes()
	for _, mode := range []string{"content", "count"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				acc, err := newGrepAccum("needle", false, 1<<30, mode, 0)
				if err != nil {
					b.Fatal(err)
				}
				acc.feed("corpus.txt", data)
			}
		})
	}
}
