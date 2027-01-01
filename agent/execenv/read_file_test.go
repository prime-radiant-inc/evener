package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testwait"
)

// The read_file and edit windows present a whole (already capped) file as
// lines. Splitting the whole file into per-line strings amplifies a
// newline-heavy file at the read cap into ~16 bytes of slice header for every
// line — gigabytes past the cap the read just enforced — so the windows are
// streamed instead. The boundary tables below pin byte-identical output; the
// allocation probes pin that no window materializes every line (issue #4556).

// lineHeavyBytes sizes the all-newline buffers below. Holding a string header for
// each of their lines would take 64 MiB, far over the 1 MiB the tests allow.
const lineHeavyBytes = 4 << 20

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestNumberLinesBoundsWindowAllocationOnALineHeavyFile pins the bound the
// reviewer's measurement demanded: numbering a line-heavy buffer near the read
// cap must not allocate per line for every line in it.
func TestNumberLinesBoundsWindowAllocationOnALineHeavyFile(t *testing.T) {
	text := strings.Repeat("\n", lineHeavyBytes)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	NumberLines(text, nil, nil)
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("numbering a %d-byte line-heavy buffer allocated %d bytes, want a streamed window", len(text), allocated)
	}
}

// TestEachLineYieldsSplitSegments guards the streaming primitive itself: it
// must yield exactly the segments strings.Split(text, "\n") yields, including
// the final (possibly empty) one, and stop the moment visit says so.
func TestEachLineYieldsSplitSegments(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"", "a", "a\n", "\n", "a\nb", "a\nb\n", "\n\n", "a\r\nb"} {
		want := strings.Split(text, "\n")
		var got []string
		eachLine(text, func(line string) bool {
			got = append(got, line)
			return false
		})
		if !slices.Equal(got, want) {
			t.Fatalf("eachLine(%q) = %q, want %q", text, got, want)
		}
		got = got[:0]
		eachLine(text, func(line string) bool {
			got = append(got, line)
			return true
		})
		if len(got) != 1 {
			t.Fatalf("eachLine(%q) visited %d segments after stop, want 1", text, len(got))
		}
	}
}

// signalingDeadlineReader signals when a read begins and parks until its read
// deadline is yanked to now, so a test can cancel during an ACTIVE read rather
// than on readBounded's entry check.
type signalingDeadlineReader struct {
	reading  chan struct{}
	yanked   chan struct{}
	readOnce sync.Once
	yankOnce sync.Once
}

func newSignalingDeadlineReader() *signalingDeadlineReader {
	return &signalingDeadlineReader{reading: make(chan struct{}), yanked: make(chan struct{})}
}

func (r *signalingDeadlineReader) Read([]byte) (int, error) {
	r.readOnce.Do(func() { close(r.reading) })
	<-r.yanked
	return 0, os.ErrDeadlineExceeded
}

// SetReadDeadline arms on a future deadline and treats a non-future one as the
// cancellation yank, unblocking the parked Read.
func (r *signalingDeadlineReader) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		return nil
	}
	if !t.After(time.Now()) {
		r.yankOnce.Do(func() { close(r.yanked) })
	}
	return nil
}

// TestReadBoundedCancelsAnActiveRead pins the mid-read yank in armStreamDeadline
// at readBounded, the shared bounded-read constructor both file-tool arms use: a
// ctx cancelled while the read is genuinely parked in Read must end it with the
// cancellation promptly. The reader signals on Read entry, so cancellation
// cannot land on readBounded's entry check (the earlier test's weakness) — the
// read is provably active before cancel is called.
func TestReadBoundedCancelsAnActiveRead(t *testing.T) {
	t.Parallel()
	r := newSignalingDeadlineReader()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := readBounded(ctx, r, r, 1<<20)
		done <- err
	}()
	select {
	case <-r.reading: // the read is active, well past the entry check
	case <-time.After(3 * time.Second):
		t.Fatal("readBounded never entered the read")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a read cancelled while active = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a read cancelled while active did not return: the mid-read yank is broken")
	}
}

// refusingDeadlineSetter models an ordinary regular file: SetReadDeadline is
// refused, so armStreamDeadline arms no watcher and the read never fails on its
// own when the context is cancelled.
type refusingDeadlineSetter struct{}

func (refusingDeadlineSetter) SetReadDeadline(time.Time) error { return os.ErrNoDeadline }

// stagedReader returns one chunk, then parks until the test releases it, so a
// cancellation can land after reading began but before the read finishes.
type stagedReader struct {
	first   chan struct{}
	release chan struct{}
	reads   int
}

func (r *stagedReader) Read(p []byte) (int, error) {
	r.reads++
	switch r.reads {
	case 1:
		close(r.first)
		return copy(p, "first chunk"), nil
	default:
		<-r.release
		return 0, io.EOF
	}
}

// TestReadBoundedStopsOnCancellationWithoutDeadlineSupport is MEDIUM 1: a read
// that cannot take a deadline (an ordinary regular file) never fails for a
// cancellation, and readBounded re-checked ctx only when io.ReadAll failed — so
// a cancelled edit_file/apply_patch read could return successful data and the
// tool would proceed to write. Cancellation must stop the read and suppress the
// successful result.
func TestReadBoundedStopsOnCancellationWithoutDeadlineSupport(t *testing.T) {
	t.Parallel()
	r := &stagedReader{first: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, _, err := readBounded(ctx, r, refusingDeadlineSetter{}, 1<<20)
		done <- result{data, err}
	}()
	select {
	case <-r.first: // the read has begun
	case <-time.After(3 * time.Second):
		t.Fatal("readBounded never began reading")
	}
	cancel()
	close(r.release)
	select {
	case res := <-done:
		if res.err == nil {
			t.Fatalf("readBounded returned %d bytes, nil after cancellation without deadline support; want the cancellation", len(res.data))
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("readBounded after cancellation = %v, want context.Canceled", res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled read without deadline support did not return")
	}
}

// stalledAferoFile stands in for the off arm's #4611 hole: a directly-named
// size-0 regular whose read never yields — the poll-registered kmsg shape,
// root-only in practice — so only a read deadline can end it. Read parks until
// the deadline SetReadDeadline schedules elapses, then reports the poller's
// timeout; Stat reports a regular file of size 0, the shape the off arm admits.
type stalledAferoFile struct {
	afero.File
	fired chan struct{}
	once  sync.Once
}

func newStalledAferoFile() *stalledAferoFile {
	return &stalledAferoFile{fired: make(chan struct{})}
}

func (f *stalledAferoFile) Read([]byte) (int, error) {
	<-f.fired
	return 0, os.ErrDeadlineExceeded
}

func (f *stalledAferoFile) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		return nil
	}
	d := time.Until(t)
	go func() {
		if d > 0 {
			time.Sleep(d)
		}
		f.once.Do(func() { close(f.fired) })
	}()
	return nil
}

func (f *stalledAferoFile) Stat() (os.FileInfo, error) { return stalledAferoInfo{}, nil }
func (f *stalledAferoFile) Close() error               { return nil }

type stalledAferoInfo struct{}

func (stalledAferoInfo) Name() string       { return "kmsg-shaped" }
func (stalledAferoInfo) Size() int64        { return 0 }
func (stalledAferoInfo) Mode() os.FileMode  { return 0o644 }
func (stalledAferoInfo) ModTime() time.Time { return time.Time{} }
func (stalledAferoInfo) IsDir() bool        { return false }
func (stalledAferoInfo) Sys() any           { return nil }

// stalledAferoFS serves the stalled file; only OpenFile is reached.
type stalledAferoFS struct{ afero.Fs }

func (stalledAferoFS) OpenFile(string, int, os.FileMode) (afero.File, error) {
	return newStalledAferoFile(), nil
}

// TestReadFileCappedBoundsAStalledRead is #4611's off-arm half: with no sandbox
// the whole-file read is afero-backed and had no stall deadline, so a
// directly-named size-0 poll-registered never-ready regular blocked it
// indefinitely. The read must be bounded in time like the sandboxed arm's.
func TestReadFileCappedBoundsAStalledRead(t *testing.T) {
	// Not parallel: shrinks the package-wide grepReadStallTimeout.
	orig := grepReadStallTimeout
	grepReadStallTimeout = 100 * time.Millisecond
	t.Cleanup(func() { grepReadStallTimeout = orig })

	done := make(chan error, 1)
	go func() {
		_, err := readFileCapped(stalledAferoFS{}, "kmsg-shaped")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errGrepStreamStalled) {
			t.Fatalf("readFileCapped on a never-ready regular = %v, want the stall error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("readFileCapped on a never-ready regular never returned: the off arm has no stall bound")
	}
}

// TestReadFileCappedCtxObservesCancellation pins the ctx half of the off arm's
// bounded read: an already-cancelled call answers with the cancellation rather
// than parking on the stream it would have read.
func TestReadFileCappedCtxObservesCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := readFileCappedCtx(ctx, stalledAferoFS{}, "kmsg-shaped")
		done <- err
	}()
	if err := testwait.Receive(t, "readFileCappedCtx(cancelled) to return", done); !errors.Is(err, context.Canceled) {
		t.Fatalf("readFileCappedCtx(cancelled) = %v, want context.Canceled", err)
	}
}

// TestOffArmReadHandleIsAConcreteOSFile pins the mechanism readFileCappedCtx's
// stall bound depends on: the OS-backed afero handle must be a concrete
// *os.File, so readFileCappedCtx's readDeadlineSetter assertion engages on a
// pollable mount. A future afero layer that wrapped the handle in another type
// would silently drop the bound — the synthetic stall test above could not see
// it — so this fails first. A real procfs regular needs root, so the synthetic
// stalledAferoFile is the only deterministic behavioral check; this pins the
// type underneath it.
func TestOffArmReadHandleIsAConcreteOSFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file.txt")
	writeTestFile(t, path, "x\n")
	f, err := afero.NewOsFs().OpenFile(path, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, ok := f.(*os.File); !ok {
		t.Fatalf("OS-backed afero handle is %T, want *os.File: readFileCappedCtx's deadline assertion would not engage", f)
	}
	if _, ok := f.(readDeadlineSetter); !ok {
		t.Fatalf("OS-backed afero handle %T does not implement SetReadDeadline: the stall bound would not arm", f)
	}
}

// readBounded is the single bounded read under every whole-file read; these
// tests pin its byte-cap contract directly, at small limits, against synthetic
// inputs.

// endlessReader never ends, the shape a device (/dev/zero) or an oversized
// procfs regular presents as.
type endlessReader struct{}

func (endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

// errTestRead is the sentinel errReader yields, so the propagation test can
// tell a real read failure from the cap's refusal.
var errTestRead = errors.New("test read failure")

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errTestRead }

func TestReadBounded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		r       io.Reader
		limit   int64
		want    []byte
		wantOvr bool
		wantErr error
	}{
		{"past limit", endlessReader{}, 1 << 10, nil, true, nil},
		{"under limit", bytes.NewReader([]byte("payload well under the cap\n")), 1 << 10, []byte("payload well under the cap\n"), false, nil},
		{"exact limit", bytes.NewReader([]byte("aaaa")), 4, []byte("aaaa"), false, nil},
		{"read error", errReader{}, 1 << 10, nil, false, errTestRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, over, err := readBounded(context.Background(), tc.r, nil, tc.limit)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || over {
					t.Fatalf("err=%v over=%v, want %v", err, over, tc.wantErr)
				}
				return
			}
			if err != nil || over != tc.wantOvr {
				t.Fatalf("over=%v err=%v, want over=%v", over, err, tc.wantOvr)
			}
			if tc.want != nil && !bytes.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadFileCappedReadsARegularFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file.txt")
	want := []byte("ordinary source bytes\n")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := ReadFileCapped(path)
	if err != nil {
		t.Fatalf("ReadFileCapped(regular): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadFileCapped(regular) = %q, want %q", got, want)
	}
}

func TestReadFileCappedFailsFastPastCap(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "oversize.log")
	sparseOversize(t, path)
	got, err := ReadFileCapped(path)
	if err == nil {
		t.Fatalf("ReadFileCapped(oversize) = %d bytes, nil; want the read-limit refusal", len(got))
	}
	rle, capped := errors.AsType[*ReadLimitError](err)
	if !capped {
		t.Fatalf("ReadFileCapped(oversize) err = %v, want a *ReadLimitError", err)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
}

// sparseOversize leaves a fresh file at path one byte past the whole-file
// read cap; the fixture costs no I/O.
func sparseOversize(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("create oversize: %v", err)
	}
	if err := os.Truncate(path, MaxWholeFileReadBytes+1); err != nil {
		t.Fatalf("truncate oversize: %v", err)
	}
}

// readBothWays reads path through ReadFileRichCtx and ReadFileRichAndBytesCtx
// and asserts both return the same body and metadata.
func readBothWays(t *testing.T, env *LocalExecutionEnvironment, path string, offsetLine, limitLines *int) (string, ReadFileMeta) {
	t.Helper()
	out, meta, err := env.ReadFileRichCtx(t.Context(), path, offsetLine, limitLines)
	if err != nil {
		t.Fatalf("ReadFileRichCtx(%s): %v", path, err)
	}
	wholeOut, _, wholeMeta, err := env.ReadFileRichAndBytesCtx(t.Context(), path, offsetLine, limitLines)
	if err != nil {
		t.Fatalf("ReadFileRichAndBytesCtx(%s): %v", path, err)
	}
	if wholeOut != out || wholeMeta != meta {
		t.Fatalf("ReadFileRichCtx and ReadFileRichAndBytesCtx differ for %s: meta=%+v wholeMeta=%+v", path, meta, wholeMeta)
	}
	return out, meta
}

func TestReadFileHeadOnlyPagingNeverDropsMiddle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	const total = 1500
	var sb strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&sb, "line-%04d-%s\n", i, strings.Repeat("x", 49))
	}
	path := filepath.Join(dir, "big.txt")
	writeTestFile(t, path, sb.String())

	var reader RichFileReader = env
	out, meta, err := reader.ReadFileRichCtx(t.Context(), "big.txt", nil, nil)
	if err != nil {
		t.Fatalf("ReadFileRichCtx: %v", err)
	}
	if len(out) > DefaultReadMaxBytes+512 {
		t.Fatalf("first page = %d bytes, want <= %d", len(out), DefaultReadMaxBytes+512)
	}
	if !meta.Truncated || meta.TruncatedBy != "chars" {
		t.Fatalf("meta = %+v, want Truncated=true TruncatedBy=chars", meta)
	}
	if meta.StartLine != 1 || meta.EndLine <= 0 || meta.EndLine >= total || meta.TotalLines != total {
		t.Fatalf("meta range = %+v, want StartLine=1, 0<EndLine<%d, TotalLines=%d", meta, total, total)
	}
	if !strings.Contains(out, "1\tline-0001-") {
		t.Fatalf("first page missing line 1: %.200q", out)
	}
	if !strings.Contains(out, fmt.Sprintf("%d\tline-%04d-", meta.EndLine, meta.EndLine)) {
		t.Fatalf("first page missing EndLine %d", meta.EndLine)
	}
	if strings.Contains(out, fmt.Sprintf("line-%04d-", meta.EndLine+1)) {
		t.Fatalf("first page leaked line %d past EndLine", meta.EndLine+1)
	}

	// Page seamlessly to EOF via offset = meta.EndLine + 1.
	covered := make([]bool, total+1)
	markRange := func(m ReadFileMeta, body string) {
		for n := m.StartLine; n <= m.EndLine; n++ {
			if !strings.Contains(body, fmt.Sprintf("%d\tline-%04d-", n, n)) {
				t.Fatalf("page [%d..%d] missing line %d", m.StartLine, m.EndLine, n)
			}
			if covered[n] {
				t.Fatalf("line %d covered twice", n)
			}
			covered[n] = true
		}
	}
	markRange(meta, out)

	next := meta.EndLine + 1
	for next <= total {
		pageOut, pageMeta := readBothWays(t, env, "big.txt", &next, nil)
		if pageMeta.StartLine != next {
			t.Fatalf("page StartLine = %d, want %d", pageMeta.StartLine, next)
		}
		markRange(pageMeta, pageOut)
		if pageMeta.EndLine == total {
			if pageMeta.Truncated {
				t.Fatalf("final page reported Truncated=true: %+v", pageMeta)
			}
			break
		}
		if !pageMeta.Truncated {
			t.Fatalf("intermediate page [%d..%d] reported Truncated=false", pageMeta.StartLine, pageMeta.EndLine)
		}
		next = pageMeta.EndLine + 1
	}
	for i := 1; i <= total; i++ {
		if !covered[i] {
			t.Fatalf("line %d was dropped during paging", i)
		}
	}

	// Default window stops at 2000 lines / 48 KB, while an explicit larger limit
	// is still honored when the rendered bytes fit under DefaultReadMaxBytes.
	var shortSB strings.Builder
	for i := 1; i <= 2200; i++ {
		fmt.Fprintf(&shortSB, "r%d\n", i)
	}
	shortPath := filepath.Join(dir, "short2200.txt")
	writeTestFile(t, shortPath, shortSB.String())
	defOut, defMeta, err := reader.ReadFileRichCtx(t.Context(), "short2200.txt", nil, nil)
	if err != nil {
		t.Fatalf("default 2200-line read: %v", err)
	}
	if DefaultReadLines != 2000 || DefaultReadMaxBytes != 48_000 {
		t.Fatalf("defaults = (%d lines, %d bytes), want (2000, 48000)", DefaultReadLines, DefaultReadMaxBytes)
	}
	if defMeta.StartLine != 1 || defMeta.EndLine != 2000 || defMeta.TotalLines != 2200 || !defMeta.Truncated || defMeta.TruncatedBy != "lines" {
		t.Fatalf("default 2200-line meta = %+v, want 1..2000/2200 TruncatedBy=lines", defMeta)
	}
	if !strings.Contains(defOut, "offset=2001") {
		t.Fatalf("default 2200-line read missing offset=2001 paging hint: %q", defOut[max(0, len(defOut)-120):])
	}
	expLimit := 2200
	expOut, expMeta, err := reader.ReadFileRichCtx(t.Context(), "short2200.txt", nil, &expLimit)
	if err != nil {
		t.Fatalf("explicit 2200-line read: %v", err)
	}
	if expMeta.StartLine != 1 || expMeta.EndLine != 2200 || expMeta.TotalLines != 2200 || expMeta.Truncated {
		t.Fatalf("explicit 2200-line meta = %+v, want full 1..2200 untruncated", expMeta)
	}
	if !strings.Contains(expOut, "2200\tr2200") {
		t.Fatalf("explicit 2200-line read missing final line 2200")
	}
}

func TestReadFileLineClampingAndSingleLineEscape(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	t.Run("clamps 5000-rune UTF-8 line and keeps line 2", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("é", 5000)
		p := filepath.Join(dir, "utf8-long.txt")
		writeTestFile(t, p, long+"\nsecond line\n")
		out, meta, err := env.ReadFileRichCtx(t.Context(), p, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !utf8.ValidString(out) {
			t.Fatal("clamped output is not valid UTF-8")
		}
		if meta.ClampedLines != 1 || meta.StartLine != 1 || meta.EndLine != 2 || meta.TotalLines != 2 {
			t.Fatalf("meta = %+v", meta)
		}
		if !strings.Contains(out, "2\tsecond line") {
			t.Fatalf("line 2 missing from clamped output: %.300q", out)
		}
		firstLine, _, _ := strings.Cut(out, "\n")
		if strings.Contains(firstLine, strings.Repeat("é", DefaultReadMaxLineChars+1)) {
			t.Fatalf("line 1 exceeded %d runes before clamp", DefaultReadMaxLineChars)
		}
		if !strings.Contains(firstLine, strings.Repeat("é", DefaultReadMaxLineChars)) {
			t.Fatalf("line 1 did not preserve full %d runes", DefaultReadMaxLineChars)
		}
	})

	t.Run("preserves short non-UTF-8 raw bytes verbatim", func(t *testing.T) {
		t.Parallel()
		raw := "caf\xe9 \xff\xfe\n"
		p := filepath.Join(dir, "latin1.txt")
		writeTestFile(t, p, raw)
		out, meta, err := env.ReadFileRichCtx(t.Context(), p, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if meta.ClampedLines != 0 {
			t.Fatalf("short non-UTF-8 line clamped: %+v", meta)
		}
		if !strings.Contains(out, "caf\xe9 \xff\xfe") {
			t.Fatalf("non-UTF-8 bytes corrupted: %q", out)
		}
	})

	t.Run("offset=1 limit=1 returns 5000-rune line uncut", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("é", 5000)
		p := filepath.Join(dir, "escape-5k.txt")
		writeTestFile(t, p, long+"\nline2\n")
		off, lim := 1, 1
		out, meta, err := env.ReadFileRichCtx(t.Context(), p, &off, &lim)
		if err != nil {
			t.Fatal(err)
		}
		if meta.ClampedLines != 0 || meta.Truncated {
			t.Fatalf("limit=1 escape meta = %+v", meta)
		}
		if !strings.Contains(out, long) {
			t.Fatalf("limit=1 escape did not return full 5000 runes")
		}
	})

	t.Run("offset=1 limit=1 on 60000-byte UTF-8 line slices cleanly", func(t *testing.T) {
		t.Parallel()
		huge := strings.Repeat("é", 30000) // 60,000 bytes
		p := filepath.Join(dir, "escape-60k.txt")
		writeTestFile(t, p, huge+"\n")
		off, lim := 1, 1
		out, meta := readBothWays(t, env, p, &off, &lim)
		if !utf8.ValidString(out) {
			t.Fatal("byte-sliced UTF-8 output is invalid UTF-8")
		}
		if !meta.Truncated || meta.TruncatedBy != "chars" {
			t.Fatalf("meta = %+v, want Truncated=true TruncatedBy=chars", meta)
		}
		firstLine, _, _ := strings.Cut(out, "\n")
		if len(firstLine)+1 > DefaultReadMaxBytes {
			t.Fatalf("sliced row len = %d, want <= %d", len(firstLine)+1, DefaultReadMaxBytes)
		}
		_, footer, ok := strings.Cut(out, "\n")
		if !ok || !strings.Contains(footer, "1") || !strings.Contains(footer, "60000") {
			t.Fatalf("footer should include line number 1 and byte length 60000: %.300q", out)
		}
	})

	t.Run("overflow hint continues past the shown bytes", func(t *testing.T) {
		t.Parallel()
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Skipf("no POSIX sh on PATH: %v", err)
		}
		// Distinct bytes: a hint that restarts at byte 0 cannot match the bytes
		// that follow the prefix this read already returned.
		raw := make([]byte, 120_000)
		for i := range raw {
			raw[i] = byte('!') + byte(i%90)
		}
		p := filepath.Join(dir, "hint-120k.txt")
		if err := os.WriteFile(p, append(append([]byte(nil), raw...), '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		off, lim := 1, 1
		out, meta, err := env.ReadFileRichCtx(t.Context(), p, &off, &lim)
		if err != nil {
			t.Fatal(err)
		}
		if !meta.Truncated || meta.TruncatedBy != "chars" {
			t.Fatalf("meta = %+v, want Truncated=true TruncatedBy=chars", meta)
		}
		body, _, ok := strings.Cut(out, "\n[")
		if !ok {
			t.Fatalf("overflow output has no footer: %.300q", out)
		}
		const prefix = "1\t"
		if !strings.HasPrefix(body, prefix) || !strings.HasSuffix(body, "\n") {
			t.Fatalf("overflow body is not one numbered line: %.120q", body)
		}
		shown := len(body) - len(prefix) - 1
		if shown <= 0 || shown >= len(raw) {
			t.Fatalf("shown = %d bytes, want 0 < shown < %d", shown, len(raw))
		}

		const marker = "To inspect further bytes: "
		_, rest, ok := strings.Cut(out, marker)
		if !ok {
			t.Fatalf("overflow footer has no recovery command: %.300q", out)
		}
		cmd, _, ok := strings.Cut(rest, "]")
		if !ok {
			t.Fatalf("overflow footer has no closing bracket: %.300q", out)
		}
		cmdOut, err := exec.Command(sh, "-c", cmd).Output()
		if err != nil {
			t.Fatalf("hint command %q: %v", cmd, err)
		}
		want := raw[shown:]
		if len(want) > DefaultReadMaxBytes {
			want = want[:DefaultReadMaxBytes]
		}
		if !bytes.Equal(cmdOut, want) {
			t.Fatalf("hint %q returned %d bytes starting %q, want %d bytes from offset %d starting %q",
				cmd, len(cmdOut), cmdOut[:min(len(cmdOut), 20)], len(want), shown, want[:min(len(want), 20)])
		}
		if bytes.Equal(cmdOut, raw[:len(cmdOut)]) {
			t.Fatalf("hint %q re-reads the already-shown prefix", cmd)
		}
		if footerLen := len(out) - len(body); footerLen > readFooterCap(0) {
			t.Fatalf("footer = %d bytes, want <= %d", footerLen, readFooterCap(0))
		}
		if len(out) > readMaxTotalBytes() {
			t.Fatalf("overflow output = %d bytes, want <= %d", len(out), readMaxTotalBytes())
		}
	})

	t.Run("long path around the footer cap keeps output within caps", func(t *testing.T) {
		t.Parallel()
		// A real filesystem rejects these paths, so the fixture lives in memory.
		memfs := afero.NewMemMapFs()
		const baseDir = "/work"
		env := NewLocalExecutionEnvironment(baseDir).SetFs(memfs)
		t.Cleanup(env.Cleanup)

		raw := make([]byte, 120_000)
		for i := range raw {
			raw[i] = byte('!') + byte(i%90)
		}
		buildPath := func(n int) string {
			seg := strings.Repeat("d", 100)
			var parts []string
			for len(filepath.Join(parts...)) < n {
				parts = append(parts, seg)
			}
			return filepath.Join(append(parts, "target.txt")...)
		}

		const marker = "To inspect further bytes: "
		cases := []struct {
			name     string
			pathLen  int
			wantHint bool
		}{
			// The footer's fixed text is under 200 bytes, so a path this far
			// below footerCap keeps the command while the path above it forces
			// the short notice.
			{name: "near cap", pathLen: readFooterCap(0) - 300, wantHint: true},
			{name: "over cap", pathLen: readFooterCap(0) + 100, wantHint: false},
		}
		for _, tc := range cases {
			relPath := buildPath(tc.pathLen)
			fullPath := filepath.Join(baseDir, relPath)
			if err := memfs.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := afero.WriteFile(memfs, fullPath, append(append([]byte(nil), raw...), '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			off, lim := 1, 1
			out, meta, err := env.ReadFileRichCtx(t.Context(), relPath, &off, &lim)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if !meta.Truncated || meta.TruncatedBy != "chars" {
				t.Fatalf("%s: meta = %+v, want Truncated=true TruncatedBy=chars", tc.name, meta)
			}
			body, footer, ok := strings.Cut(out, "\n[")
			if !ok || footer == "" {
				t.Fatalf("%s: output has no footer: %.300q", tc.name, out)
			}
			footer = "\n[" + footer
			if len(out) > readMaxTotalBytes() {
				t.Fatalf("%s: output = %d bytes, want <= %d", tc.name, len(out), readMaxTotalBytes())
			}
			if len(footer) > readFooterCap(0) {
				t.Fatalf("%s: footer = %d bytes, want <= %d", tc.name, len(footer), readFooterCap(0))
			}
			_, rest, hasHint := strings.Cut(footer, marker)
			if hasHint != tc.wantHint {
				t.Fatalf("%s: hint present = %t, want %t: footer %d bytes", tc.name, hasHint, tc.wantHint, len(footer))
			}
			if !tc.wantHint {
				continue
			}
			cmd, _, ok := strings.Cut(rest, "]")
			if !ok {
				t.Fatalf("%s: hint has no closing bracket: %.300q", tc.name, footer)
			}
			shown := len(body) - len("1\t") - 1
			want := fmt.Sprintf("tail -c +%d | head -c %d", shown+1, DefaultReadMaxBytes)
			if !strings.Contains(cmd, want) {
				t.Fatalf("%s: hint %q does not continue at byte %d: want substring %q", tc.name, cmd, shown+1, want)
			}
		}
	})
}

// TestReadFileOverflowRowEndsAtRuneBoundary pins which bytes of a single-line
// overflow stay in the shown row when the byte-cap cut lands inside a run of
// UTF-8 continuation bytes.
func TestReadFileOverflowRowEndsAtRuneBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	cases := []struct {
		name   string
		file   string
		prefix string
		want   string
	}{
		{
			// The cut at the byte budget lands inside a run of stray UTF-8
			// continuation bytes. The backward boundary walk cannot tell which of
			// them the cut orphaned, so the shown row drops the whole run instead
			// of rendering orphaned bytes as replacement characters, and keeps
			// every x that fits before it.
			name:   "stray continuation bytes across the byte cap are dropped from the shown row",
			file:   "stray-continuation.txt",
			prefix: strings.Repeat("x", 10),
			want:   strings.Repeat("x", 10),
		},
		{
			// Same shape as the ASCII case, but the rune that fits before the
			// stray run is two bytes wide: the shown row keeps it, so the
			// recovery hint starts at the first stray byte rather than one rune
			// early.
			name:   "a multi-byte rune before the continuation run is kept in the shown row",
			file:   "multibyte-before-run.txt",
			prefix: "xxxxxxxx\u00e9",
			want:   "xxxxxxxx\u00e9",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := append([]byte(tc.prefix), bytes.Repeat([]byte{0x80}, 59_990)...)
			p := filepath.Join(dir, tc.file)
			if err := os.WriteFile(p, append(append([]byte(nil), raw...), '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			off, lim := 1, 1
			out, meta, err := env.ReadFileRichCtx(t.Context(), p, &off, &lim)
			if err != nil {
				t.Fatal(err)
			}
			if !meta.Truncated || meta.TruncatedBy != "chars" {
				t.Fatalf("meta = %+v, want Truncated=true TruncatedBy=chars", meta)
			}
			body, _, ok := strings.Cut(out, "\n[")
			if !ok {
				t.Fatalf("overflow output has no footer: %.300q", out)
			}
			const prefix = "1\t"
			if !strings.HasPrefix(body, prefix) || !strings.HasSuffix(body, "\n") {
				t.Fatalf("overflow body is not one numbered line: %.120q", body)
			}
			content := strings.TrimSuffix(strings.TrimPrefix(body, prefix), "\n")
			if content != tc.want {
				t.Fatalf("shown row = %q, want %q", content, tc.want)
			}
		})
	}
}

// Not parallel: mutates package-level ReadTotalLinesScanCap.
func TestReadFileEmptyAndPastEOFNotices(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, meta := readBothWays(t, env, emptyPath, nil, nil)
	if out == "" {
		t.Fatal("empty file returned silent empty string")
	}
	if meta.StartLine != 0 || meta.EndLine != 0 || meta.TotalLines != 0 || meta.PastEOF {
		t.Fatalf("empty file meta = %+v", meta)
	}

	threePath := filepath.Join(dir, "three.txt")
	writeTestFile(t, threePath, "a\nb\nc\n")
	off := 50
	out, meta = readBothWays(t, env, threePath, &off, nil)
	if out == "" {
		t.Fatal("past EOF returned silent empty string")
	}
	if !meta.PastEOF || meta.TotalLines != 3 || meta.StartLine != 0 || meta.EndLine != 0 {
		t.Fatalf("past EOF meta = %+v", meta)
	}
	if !strings.Contains(out, "3") || !strings.Contains(out, "50") {
		t.Fatalf("past EOF notice missing line counts: %q", out)
	}

	origCap := ReadTotalLinesScanCap
	ReadTotalLinesScanCap = 1024
	t.Cleanup(func() { ReadTotalLinesScanCap = origCap })

	largePath := filepath.Join(dir, "over-cap.txt")
	largeBody := strings.Repeat("thirty chars line content!!\n", 50) // 1,400 bytes > 1,024
	writeTestFile(t, largePath, largeBody)
	off = 999
	_, meta = readBothWays(t, env, largePath, &off, nil)
	if !meta.PastEOF || meta.TotalLines != 50 || meta.StartLine != 0 {
		t.Fatalf("over-cap past EOF meta = %+v, want PastEOF=true TotalLines=50", meta)
	}
}

func TestReadFileCompactTabAwarePrefixes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	spacePath := filepath.Join(dir, "spaces.go")
	writeTestFile(t, spacePath, "func main() {\n    return\n}\n")
	out, err := env.ReadFileCtx(t.Context(), spacePath, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantSpace := "1\tfunc main() {\n2\t    return\n3\t}\n"
	if out != wantSpace {
		t.Fatalf("space-indented output = %q, want %q", out, wantSpace)
	}

	tabPath := filepath.Join(dir, "tabs.go")
	writeTestFile(t, tabPath, "func main() {\n\treturn\n}\n")
	out, err = env.ReadFileCtx(t.Context(), tabPath, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantTab := "1:func main() {\n2:\treturn\n3:}\n"
	if out != wantTab {
		t.Fatalf("tab-indented output = %q, want %q", out, wantTab)
	}
}

// Not parallel: mutates package-level ReadTotalLinesScanCap.
func TestReadFileNegativeOffsetTailAndLargeFileEquivalence(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	// 10-line file with offset=-3
	tenPath := filepath.Join(dir, "ten.txt")
	var sb strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&sb, "line-%d\n", i)
	}
	writeTestFile(t, tenPath, sb.String())
	off := -3
	out, meta := readBothWays(t, env, tenPath, &off, nil)
	if meta.StartLine != 8 || meta.EndLine != 10 || meta.TotalLines != 10 || !meta.TailMode || meta.Truncated {
		t.Fatalf("offset=-3 meta = %+v", meta)
	}
	for _, want := range []string{"8\tline-8\n", "9\tline-9\n", "10\tline-10\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "7\tline-7") {
		t.Fatalf("unexpected line 7 in %q", out)
	}

	// 150-line file with offset=-100, limit=5 -> lines 51-55 forward.
	sb.Reset()
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&sb, "row-%03d\n", i)
	}
	f150 := filepath.Join(dir, "f150.txt")
	writeTestFile(t, f150, sb.String())
	off, lim := -100, 5
	out, meta = readBothWays(t, env, f150, &off, &lim)
	if meta.StartLine != 51 || meta.EndLine != 55 || meta.TotalLines != 150 || !meta.TailMode {
		t.Fatalf("offset=-100 limit=5 meta = %+v", meta)
	}
	if !strings.Contains(out, "51\trow-051\n") || !strings.Contains(out, "55\trow-055\n") || strings.Contains(out, "56\trow-056") {
		t.Fatalf("unexpected rows for offset=-100 limit=5: %q", out)
	}

	// offset=-500 (no limit) where 500 lines exceed DefaultReadMaxBytes -> tail-most lines ending at 600.
	sb.Reset()
	pad := strings.Repeat("z", 190)
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&sb, "n-%04d-%s\n", i, pad)
	}
	f600 := filepath.Join(dir, "f600.txt")
	writeTestFile(t, f600, sb.String())
	off = -500
	out, meta = readBothWays(t, env, f600, &off, nil)
	if meta.EndLine != 600 || meta.StartLine <= 101 || meta.TotalLines != 600 || !meta.Truncated || meta.TruncatedBy != "chars" || !meta.TailMode {
		t.Fatalf("tail byte-cap meta = %+v", meta)
	}
	if len(out) > DefaultReadMaxBytes+512 {
		t.Fatalf("tail output = %d bytes, want <= %d", len(out), DefaultReadMaxBytes+512)
	}
	if !strings.Contains(out, "600\tn-0600-") || !strings.Contains(out, fmt.Sprintf("%d\tn-%04d-", meta.StartLine, meta.StartLine)) {
		t.Fatalf("tail missing expected end or start lines: %.200q", out)
	}
	if strings.Contains(out, fmt.Sprintf("n-%04d-", meta.StartLine-1)) {
		t.Fatalf("tail leaked earlier line %d", meta.StartLine-1)
	}

	// Large-file (>ReadTotalLinesScanCap) tail read behavior.
	origCap := ReadTotalLinesScanCap
	ReadTotalLinesScanCap = 4096
	t.Cleanup(func() { ReadTotalLinesScanCap = origCap })

	sb.Reset()
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&sb, "tail-row-%04d-%s\n", i, strings.Repeat("y", 20))
	}
	bigTail := filepath.Join(dir, "big-tail.txt")
	writeTestFile(t, bigTail, sb.String())

	// offset=-5 does not reach byte 0 -> unnumbered lines.
	off = -5
	out, meta = readBothWays(t, env, bigTail, &off, nil)
	if meta.StartLine != 0 || meta.EndLine != 0 || meta.TotalLines != 0 || !meta.TailMode {
		t.Fatalf("unnumbered large tail meta = %+v", meta)
	}
	if strings.Contains(out, "1\t") || strings.Contains(out, "1:") || strings.Contains(out, "296\t") {
		t.Fatalf("unnumbered tail emitted line numbers: %q", out)
	}
	for i := 296; i <= 300; i++ {
		if !strings.Contains(out, fmt.Sprintf("tail-row-%04d-", i)) {
			t.Fatalf("unnumbered tail missing line %d: %q", i, out)
		}
	}
	if strings.Contains(out, "tail-row-0295-") {
		t.Fatalf("unnumbered tail included line 295: %q", out)
	}

	// Sandbox parity for negative offset on >ReadTotalLinesScanCap.
	sbEnv, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	sbBigTail := filepath.Join(worktree, "sb-big-tail.txt")
	writeTestFile(t, sbBigTail, sb.String())
	sbOut, sbMeta, sbErr := sbEnv.ReadFileRichCtx(t.Context(), sbBigTail, &off, nil)
	offPlain := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(offPlain.Cleanup)
	plainOut, plainMeta, plainErr := offPlain.ReadFileRichCtx(t.Context(), sbBigTail, &off, nil)
	if sbErr != nil || plainErr != nil || sbOut != plainOut || sbMeta != plainMeta {
		t.Fatalf("sandbox parity failed for negative offset: sbErr=%v plainErr=%v sbMeta=%+v plainMeta=%+v", sbErr, plainErr, sbMeta, plainMeta)
	}

	// offset=-9999 reaches byte 0 -> real 1-based line numbers.
	off = -9999
	out, meta = readBothWays(t, env, bigTail, &off, nil)
	if meta.StartLine != 1 || meta.EndLine != 300 || meta.TotalLines != 300 || !meta.TailMode {
		t.Fatalf("full-reach large tail meta = %+v", meta)
	}
	if !strings.Contains(out, "1\ttail-row-0001-") || !strings.Contains(out, "300\ttail-row-0300-") {
		t.Fatalf("full-reach large tail missing numbered lines: %.200q", out)
	}

	// NUL byte in the last 64 KiB of a >ReadTotalLinesScanCap file still fails with errReadBinaryFile.
	nulTail := filepath.Join(dir, "nul-tail.bin")
	nulContent := sb.String() + "bad\x00tail\n"
	writeTestFile(t, nulTail, nulContent)
	off = -5
	_, _, err := env.ReadFileRichCtx(t.Context(), nulTail, &off, nil)
	if !errors.Is(err, errReadBinaryFile) {
		t.Fatalf("NUL in tail err = %v, want errReadBinaryFile", err)
	}
	_, _, _, err = env.ReadFileRichAndBytesCtx(t.Context(), nulTail, &off, nil)
	if !errors.Is(err, errReadBinaryFile) {
		t.Fatalf("whole-file NUL in tail err = %v, want errReadBinaryFile", err)
	}
}

// Not parallel: mutates package-level ReadTotalLinesScanCap.
func TestReadFileLargeFileNonEOFOmitsTotalLinesScan(t *testing.T) {
	origCap := ReadTotalLinesScanCap
	origWhole := readWindowWholeBelow
	ReadTotalLinesScanCap = 4096
	readWindowWholeBelow = 1024
	t.Cleanup(func() { ReadTotalLinesScanCap = origCap })
	t.Cleanup(func() { readWindowWholeBelow = origWhole })

	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	var sb strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&sb, "line-%04d-%s\n", i, strings.Repeat("a", 30)) // > 20 KB
	}
	path := filepath.Join(dir, "large.txt")
	writeTestFile(t, path, sb.String())
	counter := &bytesCountedFS{Fs: afero.NewOsFs()}
	env.SetFs(counter)

	off, lim := 1, 5
	out, meta, err := env.ReadFileRichCtx(t.Context(), "large.txt", &off, &lim)
	if err != nil {
		t.Fatal(err)
	}
	if meta.TotalLines != 0 || meta.StartLine != 1 || meta.EndLine != 5 || meta.Truncated {
		t.Fatalf("meta = %+v, want TotalLines=0 StartLine=1 EndLine=5 Truncated=false", meta)
	}
	if counter.Bytes() > readWindowChunk+readWindowHeadBytes {
		t.Fatalf("large non-EOF window read %d bytes, expected single-chunk window scan (<= %d)", counter.Bytes(), readWindowChunk+readWindowHeadBytes)
	}

	plain := NewLocalExecutionEnvironment(dir)
	t.Cleanup(plain.Cleanup)
	plainOut, plainMeta := readBothWays(t, plain, "large.txt", &off, &lim)
	if out != plainOut || meta != plainMeta {
		t.Fatalf("equivalence failed: out=%q plainOut=%q meta=%+v plainMeta=%+v", out, plainOut, meta, plainMeta)
	}
}

func TestNumberLinesNegativeOffsetKeepsTailMostLines(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	pad := strings.Repeat("z", 190)
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&sb, "n-%04d-%s\n", i, pad)
	}
	text := sb.String()
	off := -500

	gotStr := NumberLines(text, &off, nil)
	if len(gotStr) > DefaultReadMaxBytes {
		t.Fatalf("NumberLines len = %d, want <= %d", len(gotStr), DefaultReadMaxBytes)
	}
	if !strings.Contains(gotStr, "600\tn-0600-") {
		t.Fatalf("NumberLines negative offset dropped final line 600; head starts with %.120q", gotStr)
	}
	if strings.Contains(gotStr, "101\tn-0101-") {
		t.Fatalf("NumberLines negative offset kept oldest line 101 instead of tail-most lines")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "tail.txt")
	writeTestFile(t, path, text)
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)
	richOut, _, err := env.ReadFileRichCtx(t.Context(), path, &off, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(richOut, gotStr) {
		t.Fatalf("ReadFileRichCtx tail rows do not match NumberLines rows")
	}
}

// Not parallel: mutates package-level ReadTotalLinesScanCap.
func TestReadFileLongPathStaysUnderRegistryCap(t *testing.T) {
	// The fixture path is ~2,500 bytes, past macOS PATH_MAX (1024), so it lives
	// in an in-memory filesystem where that length is legal on every platform.
	baseDir := "/work"
	memfs := afero.NewMemMapFs()
	// Build a ~2,500-byte valid path under baseDir (each component < 255 bytes).
	seg := strings.Repeat("d", 100)
	var relParts []string
	for len(filepath.Join(relParts...)) < 2450 {
		relParts = append(relParts, seg)
	}
	relPath := filepath.Join(append(relParts, "target.txt")...)
	if len(relPath) < 2400 {
		t.Fatalf("fixture relPath len = %d, want >= 2400", len(relPath))
	}
	fullPath := filepath.Join(baseDir, relPath)
	if err := memfs.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(baseDir).SetFs(memfs)
	t.Cleanup(env.Cleanup)

	// Case 1: single-line overflow (60,000 bytes) with limit=1.
	if err := afero.WriteFile(memfs, fullPath, []byte(strings.Repeat("x", 60000)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	off, lim := 1, 1
	out, meta := readBothWays(t, env, relPath, &off, &lim)
	if rc := utf8.RuneCountInString(out); rc > 50_000 {
		t.Fatalf("single-line overflow with %d-byte path produced %d runes, want <= 50000", len(relPath), rc)
	}
	if !meta.Truncated || meta.TruncatedBy != "chars" {
		t.Fatalf("meta = %+v, want Truncated=true TruncatedBy=chars", meta)
	}
	if !strings.Contains(out, relPath) || !strings.Contains(out, "60000") {
		t.Fatalf("single-line overflow footer missing path or byte count")
	}

	// Case 2: unnumbered large-file tail (>ReadTotalLinesScanCap) exceeding 48 KB,
	// with the fixture itself past readWindowWholeBelow so this read takes
	// scanTailWindowSeekerRich rather than the whole-file renderTextReadRich path.
	origCap := ReadTotalLinesScanCap
	ReadTotalLinesScanCap = 4096
	t.Cleanup(func() { ReadTotalLinesScanCap = origCap })

	var sb strings.Builder
	pad := strings.Repeat("y", 190)
	for i := 1; i <= 720; i++ {
		fmt.Fprintf(&sb, "n-%04d-%s\n", i, pad)
	}
	if int64(sb.Len()) <= readWindowWholeBelow || sb.Len() < 140_000 {
		t.Fatalf("tail fixture is %d bytes, want > readWindowWholeBelow (%d) and >= 140000", sb.Len(), readWindowWholeBelow)
	}
	if err := afero.WriteFile(memfs, fullPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	off = -500
	out, meta = readBothWays(t, env, relPath, &off, nil)
	if rc := utf8.RuneCountInString(out); rc > 50_000 {
		t.Fatalf("unnumbered tail with %d-byte path produced %d runes, want <= 50000", len(relPath), rc)
	}
	if !meta.TailMode || meta.StartLine != 0 || !meta.Truncated || meta.TruncatedBy != "chars" {
		t.Fatalf("tail meta = %+v", meta)
	}
	if !strings.Contains(out, relPath) || !strings.Contains(out, "n-0720-") {
		t.Fatalf("unnumbered tail missing path header or final line")
	}
}

// TestScanLineWindowCapsTheRenderedWindow covers the cap's blind spot: it used
// to count only line content, so a file of empty lines added 0 per row while
// each row still wrote a number, a tab and a newline into the output. A file of
// empty lines with a large limit therefore never reached the cap and the window
// grew without bound, where the whole-file read of the same file refused.
//
// The cap is shrunk rather than the fixture grown: at the real 128 MiB cap the
// fixture would have to render 128 MiB to prove the same thing.
//
// Not parallel: MaxWholeFileReadBytes and DefaultReadMaxBytes are package-wide.
func TestScanLineWindowCapsTheRenderedWindow(t *testing.T) {
	orig := MaxWholeFileReadBytes
	MaxWholeFileReadBytes = 64 << 10
	t.Cleanup(func() { MaxWholeFileReadBytes = orig })

	// With DefaultReadMaxBytes (48 KB) active, 20,000 empty lines stop cleanly
	// on a line boundary inside DefaultReadMaxBytes instead of growing past 64 KiB.
	body := strings.Repeat("\n", 20000)
	out, meta, err := scanLineWindowRich(t.Context(), strings.NewReader(body), int64(len(body)), "empty.txt", nil, new(1), new(1<<30))
	if err != nil {
		t.Fatalf("empty-line window with DefaultReadMaxBytes: %v", err)
	}
	if !meta.Truncated || meta.TruncatedBy != "chars" || len(out) > DefaultReadMaxBytes+512 {
		t.Fatalf("expected DefaultReadMaxBytes head stop: len=%d meta=%+v", len(out), meta)
	}

	// When DefaultReadMaxBytes is lifted above MaxWholeFileReadBytes, the
	// rendered-window MaxWholeFileReadBytes safety cap still catches 20,000 empty
	// lines before the file ends.
	origMaxBytes := DefaultReadMaxBytes
	DefaultReadMaxBytes = 1 << 20
	t.Cleanup(func() { DefaultReadMaxBytes = origMaxBytes })
	_, _, err = scanLineWindowRich(t.Context(), strings.NewReader(body), int64(len(body)), "empty.txt", nil, new(1), new(1<<30))
	rle, capped := errors.AsType[*ReadLimitError](err)
	if !capped {
		t.Fatalf("empty-line window of a %d-byte file = %v, want a *ReadLimitError: the cap counted content only", len(body), err)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
	DefaultReadMaxBytes = origMaxBytes

	// The same cap must not disturb an ordinary window: 2,000 empty lines render
	// ~12 KB, well under it, and must come back as rows.
	got, meta, err := scanLineWindowRich(t.Context(), strings.NewReader(strings.Repeat("\n", 2000)), 2000, "empty.txt", nil, new(1), new(DefaultReadLines))
	if err != nil {
		t.Fatalf("ordinary empty-line window: %v", err)
	}
	if meta.StartLine != 1 || meta.EndLine != 2000 || meta.TotalLines != 2000 {
		t.Fatalf("ordinary empty-line meta = %+v, want 1..2000 of 2000", meta)
	}
	if !strings.HasPrefix(got, "1\t\n") || !strings.Contains(got, "2000\t\n") {
		t.Fatalf("ordinary empty-line window missing expected rows: %.200q", got)
	}
}

// The output budget stops a window before the row that would cross it, wherever
// that row comes from.
func TestReadWindowStopsBeforeTheRowThatCrossesTheByteBudget(t *testing.T) {
	t.Parallel()
	const fitting = 46
	wholeBelow := int(readWindowWholeBelow) // a larger file is scanned rather than read whole
	rows := strings.Repeat(strings.Repeat("r", 1000)+"\n", fitting)
	for _, tc := range []struct {
		name          string
		body          string
		offset, limit int
		wantStart     int
	}{
		{"a line longer than one read chunk", rows + strings.Repeat("x", 300<<10) + "\nlast\n", 1, 100, 1},
		{"an unterminated last line", strings.Repeat("h\n", wholeBelow/2) + rows + strings.Repeat("y", 1901), wholeBelow/2 + 1, 100, wholeBelow/2 + 1},
		{"a tail window", "head\n" + strings.Repeat(strings.Repeat("r", 1000)+"\n", 80), -80, 80, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := NewLocalExecutionEnvironment(t.TempDir())
			path := filepath.Join(env.WorkingDirectory(), "big.txt")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			out, meta, err := env.ReadFileRichCtx(t.Context(), path, &tc.offset, &tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if !meta.Truncated || meta.TruncatedBy != "chars" || len(out) > DefaultReadMaxBytes {
				t.Fatalf("read %d bytes, meta %+v, want a window cut by the %d-byte budget", len(out), meta, DefaultReadMaxBytes)
			}
			if want := strings.Count(strings.TrimSuffix(tc.body, "\n"), "\n") + 1; meta.StartLine != tc.wantStart || meta.EndLine < tc.wantStart+fitting-1 || meta.EndLine >= want {
				t.Fatalf("meta = %+v, want whole rows from line %d that stop short of the %d-line file", meta, tc.wantStart, want)
			}
		})
	}
}

// bytesCountedFS counts the bytes a read_file call pulls through the
// environment's filesystem. It is the seam a windowed read is measured
// through: the bytes a read returns can look right while the read still walked
// the whole file, and only a count at the filesystem boundary tells the two
// apart.
type bytesCountedFS struct {
	afero.Fs
	read atomic.Int64
}

func (c *bytesCountedFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := c.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &bytesCountedFile{File: f, fs: c}, nil
}

// Bytes reports the bytes read through the filesystem so far.
func (c *bytesCountedFS) Bytes() int64 { return c.read.Load() }

type bytesCountedFile struct {
	afero.File
	fs *bytesCountedFS
}

func (f *bytesCountedFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.fs.read.Add(int64(n))
	return n, err
}

// readWindowByteBudget is what one bounded read of a large file is allowed to
// pull through the filesystem: four scan buffers' worth, a few hundred
// kilobytes. It is a literal, not derived from the implementation's buffer
// size, so this file compiles and fails against the pre-change code — which
// reads the whole file — and measures the shape of the read rather than a
// buffer size on the code that follows it.
const readWindowByteBudget = 4 * 64 << 10

// TestReadFileWindowReadsOnlyTheWindow is read_file's cost contract for an
// offset/limit read of a large file: a window near the top of a multi-megabyte
// file must cost the window's bytes, not the file's. Before the windowed read,
// read_file loaded every byte of the file to render 20 rows, so this fixture
// cost its own 4 MiB.
func TestReadFileWindowReadsOnlyTheWindow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	const row = "line of representative text content here\n"
	content := strings.Repeat(row, (4<<20)/len(row))
	path := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write large.txt: %v", err)
	}

	counter := &bytesCountedFS{Fs: afero.NewOsFs()}
	env.SetFs(counter)

	offset, limit := 1, 20
	out, meta, err := env.ReadFileRichCtx(t.Context(), "large.txt", &offset, &limit)
	if err != nil {
		t.Fatalf("ReadFile(offset=1, limit=20): %v", err)
	}
	// The window itself must be right, so a read that returns nothing cheaply
	// cannot pass this test.
	rows := strings.Split(out, "\n")
	if len(rows) < limit {
		t.Fatalf("window = %d rows, want at least %d: %q", len(rows), limit, out)
	}
	if !strings.HasPrefix(rows[0], "1\tline of representative") || !strings.HasPrefix(rows[limit-1], "20\tline of representative") {
		t.Fatalf("window rows are not lines 1-%d of the file: first %q last %q", limit, rows[0], rows[limit-1])
	}
	if meta.StartLine != 1 || meta.EndLine != limit || meta.TotalLines != 0 {
		t.Fatalf("meta = %+v, want StartLine=1 EndLine=%d TotalLines=0", meta, limit)
	}

	if got := counter.Bytes(); got > readWindowByteBudget {
		t.Fatalf("a %d-line read of a %d-byte file read %d bytes, want at most %d: the read walked past the window",
			limit, len(content), got, readWindowByteBudget)
	}
}

// TestReadFileWindowReadsANearEOFFWindow is the same contract at the other end
// of the file: asking for 20 lines a few rows from the end must still cost the
// window, not the file. It is the case a read that must number lines cannot
// finish without scanning the file's prefix — see the remaining-cost note in
// read_window.go — so the budget here is the whole file's bytes plus a
// buffer: what it rules out is materializing the file, not scanning it.
func TestReadFileWindowReadsANearEOFFWindow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	const row = "line of representative text content here\n"
	const rows = 100000
	content := strings.Repeat(row, rows)
	path := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write large.txt: %v", err)
	}
	counter := &bytesCountedFS{Fs: afero.NewOsFs()}
	env.SetFs(counter)

	offset, limit := rows-24, 20
	out, meta, err := env.ReadFileRichCtx(t.Context(), "large.txt", &offset, &limit)
	if err != nil {
		t.Fatalf("ReadFile(near EOF): %v", err)
	}
	got := strings.Split(out, "\n")
	if len(got) < limit || !strings.HasPrefix(got[0], "99976\tline of representative") || !strings.HasPrefix(got[limit-1], "99995\tline of representative") {
		t.Fatalf("near-EOF window = %q, want 20 rows from line %d", out, offset)
	}
	if meta.StartLine != 99976 || meta.EndLine != 99995 || meta.TotalLines != 0 {
		t.Fatalf("meta = %+v, want StartLine=99976 EndLine=99995 TotalLines=0", meta)
	}
	// A line number is not a byte offset, so the scan of the prefix is
	// unavoidable; holding the file is not. The bound is the file plus one
	// buffer, which a whole-file read of the same file also meets — so the
	// claim this test carries is the allocation one, measured separately.
	if read := counter.Bytes(); read > int64(len(content))+readWindowByteBudget {
		t.Fatalf("near-EOF read pulled %d bytes for a %d-byte file", read, len(content))
	}
}

// sparseTextOversize writes a real text prefix longer than the windowed read's
// whole-file threshold and then extends the file past MaxWholeFileReadBytes with
// os.Truncate, so the tail is a hole rather than written bytes. The prefix is
// what the window reads: a hole would read as NULs and refuse the window as
// binary, so the sparse part must sit past everything the test asks for.
func sparseTextOversize(t *testing.T, path string) (prefixRows int) {
	t.Helper()
	const row = "line of representative text content here\n"
	// Two rows past the 128 KiB threshold, so the prefix alone is enough to put
	// the read on the scanning path whatever the hole contributes.
	prefixRows = readWindowNULFloor/len(row) + 2
	prefix := strings.Repeat(row, prefixRows)
	if len(prefix) <= readWindowNULFloor {
		t.Fatalf("prefix is %d bytes, want past the %d-byte whole-file threshold", len(prefix), readWindowNULFloor)
	}
	if err := os.WriteFile(path, []byte(prefix), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Truncate(path, MaxWholeFileReadBytes+1); err != nil {
		t.Fatalf("truncate %s past the cap: %v", path, err)
	}
	return prefixRows
}

// TestReadFileWindowAnswersAFilePastTheWholeFileCap is the 2 GiB sparse-log case
// from the issue at a fixture-sized cost: a file past MaxWholeFileReadBytes is
// refused by a whole-file read and answered by an offset/limit read. It is the
// contract the windowed read exists for — the cap bounded what a read holds, not
// what it may look at — so the two entries must differ here, and the whole-file
// refusal must still be the typed one.
func TestReadFileWindowAnswersAFilePastTheWholeFileCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	path := filepath.Join(dir, "oversize.log")
	rows := sparseTextOversize(t, path)
	if info, err := os.Stat(path); err != nil || info.Size() <= MaxWholeFileReadBytes {
		t.Fatalf("fixture = %v bytes (err %v), want past the %d-byte cap", info, err, MaxWholeFileReadBytes)
	}

	offset, limit := 1, 20
	out, meta, err := env.ReadFileRichCtx(t.Context(), "oversize.log", &offset, &limit)
	if err != nil {
		t.Fatalf("windowed read of an oversize file: %v", err)
	}
	got := strings.Split(out, "\n")
	if len(got) < limit {
		t.Fatalf("window = %d rows, want at least %d: %q", len(got), limit, out)
	}
	if !strings.HasPrefix(got[0], "1\tline of representative") || !strings.HasPrefix(got[limit-1], "20\tline of representative") {
		t.Fatalf("window rows are not lines 1-%d of the file: first %q last %q", limit, got[0], got[limit-1])
	}
	if meta.StartLine != 1 || meta.EndLine != limit || meta.TotalLines != 0 {
		t.Fatalf("meta = %+v, want StartLine=1 EndLine=%d TotalLines=0", meta, limit)
	}
	if rows < limit {
		t.Fatalf("fixture holds %d rows, fewer than the %d-row window", rows, limit)
	}

	_, wholeErr := env.ReadFileCtx(t.Context(), "oversize.log", nil, nil)
	rle, capped := errors.AsType[*ReadLimitError](wholeErr)
	if !capped {
		t.Fatalf("whole-file read of an oversize file err = %v, want a *ReadLimitError", wholeErr)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
	// The refusal must name read_file's own way past the cap. The shared text
	// only points at shell tools, so a model that follows it never finds
	// offset/limit. Matched by sentinel, so rewording the hint keeps this test.
	if !errors.Is(wholeErr, errReadFileCapHint) {
		t.Fatalf("whole-file refusal does not carry read_file's offset/limit hint: %v", wholeErr)
	}
}

// read_file's offset/limit read takes a windowed path, while
// ReadFileRichAndBytesCtx still loads the whole file. These tests hold the two
// to the same answer, and they name nothing introduced with the windowed read:
// they compile and pass against the pre-change code, where both entries took
// the whole-file path. That is the point of the file — a differential can only
// show a regression, never invent the contract.

// readWindowScanFloor is the fixture size above which a bounded read is
// expected to scan rather than load the file. It is a literal, not derived from
// the implementation's buffer size, so this file keeps compiling against the
// pre-change code; it only has to be comfortably above the windowed read's
// whole-file threshold.
const readWindowScanFloor = 200 << 10

// readWindowCase is one file body and one requested window.
type readWindowCase struct {
	name string
	body string
	off  *int
	lim  *int
	// wantRows is the exact numbered-row prefix rendered for the unpadded body
	// (empty for empty/past-EOF notices, which assert structured meta fields).
	wantRows   string
	wantStart  int
	wantEnd    int
	wantTotal  int
	wantPastEF bool
	exactWhole bool // true when unbounded whole file (no footer)
}

// readFileWindowGolden pins the rendered window for the edge cases issue #6427
// names: line numbering, CRLF, a missing trailing newline, bytes that are not
// UTF-8, blank lines, an empty file, an offset past the end, and the
// no-offset/no-limit defaults.
var readFileWindowGolden = []readWindowCase{
	{name: "empty file", body: "", wantStart: 0, wantEnd: 0, wantTotal: 0},
	{name: "only newline", body: "\n", wantRows: "1\t\n", wantStart: 1, wantEnd: 1, wantTotal: 1, exactWhole: true},
	{name: "single line LF", body: "a\n", wantRows: "1\ta\n", wantStart: 1, wantEnd: 1, wantTotal: 1, exactWhole: true},
	{name: "single line no newline", body: "a", wantRows: "1\ta\n", wantStart: 1, wantEnd: 1, wantTotal: 1, exactWhole: true},
	{name: "single line CRLF", body: "a\r\n", wantRows: "1\ta\n", wantStart: 1, wantEnd: 1, wantTotal: 1, exactWhole: true},
	{name: "lone CR at end", body: "a\r", wantRows: "1\ta\r\n", wantStart: 1, wantEnd: 1, wantTotal: 1, exactWhole: true},
	{name: "CR mid line", body: "a\rb\nc", wantRows: "1\ta\rb\n2\tc\n", wantStart: 1, wantEnd: 2, wantTotal: 2, exactWhole: true},
	{name: "CRLF two rows", body: "a\r\nb\r\n", wantRows: "1\ta\n2\tb\n", wantStart: 1, wantEnd: 2, wantTotal: 2, exactWhole: true},
	{name: "CRLF window", body: "a\r\nb\r\nc\r\n", off: new(2), lim: new(1), wantRows: "2\tb\n", wantStart: 2, wantEnd: 2, wantTotal: 3},
	{name: "trailing blank lines", body: "a\n\n\n", wantRows: "1\ta\n2\t\n3\t\n", wantStart: 1, wantEnd: 3, wantTotal: 3, exactWhole: true},
	{name: "mixed endings", body: "a\r\nb\nc\r\n", wantRows: "1\ta\n2\tb\n3\tc\n", wantStart: 1, wantEnd: 3, wantTotal: 3, exactWhole: true},
	{name: "no trailing newline offset 2", body: "a\nb", off: new(2), lim: new(10), wantRows: "2\tb\n", wantStart: 2, wantEnd: 2, wantTotal: 2},
	{name: "offset past single line", body: "a\n", off: new(2), lim: new(10), wantStart: 0, wantEnd: 0, wantTotal: 1, wantPastEF: true},
	{name: "offset past many lines", body: "a\nb\nc\n", off: new(9), lim: new(10), wantStart: 0, wantEnd: 0, wantTotal: 3, wantPastEF: true},
	{name: "window from the middle", body: "1\n2\n3\n4\n5\n", off: new(3), lim: new(2), wantRows: "3\t3\n4\t4\n", wantStart: 3, wantEnd: 4, wantTotal: 5},
	{name: "limit longer than the file", body: "1\n2\n", off: new(1), lim: new(100), wantRows: "1\t1\n2\t2\n", wantStart: 1, wantEnd: 2, wantTotal: 2},
	{name: "non-UTF-8 bytes", body: "caf\xe9 \xff\xfe line\nsecond \x80 line\n", wantRows: "1\tcaf\xe9 \xff\xfe line\n2\tsecond \x80 line\n", wantStart: 1, wantEnd: 2, wantTotal: 2, exactWhole: true},
	{name: "non-UTF-8 unterminated tail", body: "ok\n\xff\xfe\xfd", off: new(2), lim: new(1), wantRows: "2\t\xff\xfe\xfd\n", wantStart: 2, wantEnd: 2, wantTotal: 2},
	{name: "blank first line", body: "\nsecond\nthird\n", wantRows: "1\t\n2\tsecond\n3\tthird\n", wantStart: 1, wantEnd: 3, wantTotal: 3, exactWhole: true},
	{name: "CRLF without final terminator", body: "a\r\nb\r", wantRows: "1\ta\n2\tb\r\n", wantStart: 1, wantEnd: 2, wantTotal: 2, exactWhole: true},
	{name: "offset only", body: "a\nb\nc\n", off: new(2), wantRows: "2\tb\n3\tc\n", wantStart: 2, wantEnd: 3, wantTotal: 3},
	{name: "limit only", body: "a\nb\nc\n", lim: new(2), wantRows: "1\ta\n2\tb\n", wantStart: 1, wantEnd: 2, wantTotal: 3},
	{name: "offset zero is the default", body: "a\nb\n", off: new(0), wantRows: "1\ta\n2\tb\n", wantStart: 1, wantEnd: 2, wantTotal: 2, exactWhole: true},
	{name: "limit zero is the default", body: "a\nb\n", lim: new(0), wantRows: "1\ta\n2\tb\n", wantStart: 1, wantEnd: 2, wantTotal: 2, exactWhole: true},
}

// TestReadFileWindowGoldenRows pins the exact rows for every golden case on the
// unpadded body, and checks that the whole-file entry returns the same text and
// the same file bytes.
func TestReadFileWindowGoldenRows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	for _, tc := range readFileWindowGolden {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "fixture.txt")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			got, meta, err := env.ReadFileRichCtx(t.Context(), path, tc.off, tc.lim)
			if err != nil {
				t.Fatalf("offset/limit read: %v", err)
			}
			if got == "" {
				t.Fatalf("read returned empty string; empty/past-EOF should return non-empty notice")
			}
			if meta.StartLine != tc.wantStart || meta.EndLine != tc.wantEnd || meta.TotalLines != tc.wantTotal || meta.PastEOF != tc.wantPastEF {
				t.Fatalf("meta = %+v, want start=%d end=%d total=%d pastEOF=%v", meta, tc.wantStart, tc.wantEnd, tc.wantTotal, tc.wantPastEF)
			}
			if tc.exactWhole {
				if got != tc.wantRows {
					t.Fatalf("whole read = %q, want %q", got, tc.wantRows)
				}
			} else if tc.wantRows != "" && !strings.HasPrefix(got, tc.wantRows) {
				t.Fatalf("bounded read = %q, want prefix %q", got, tc.wantRows)
			}
			whole, raw, wholeMeta, err := env.ReadFileRichAndBytesCtx(t.Context(), path, tc.off, tc.lim)
			if err != nil {
				t.Fatalf("whole-file read: %v", err)
			}
			if whole != got {
				t.Fatalf("whole-file read = %q, offset/limit read = %q", whole, got)
			}
			if wholeMeta != meta {
				t.Fatalf("whole-file meta = %+v, offset/limit meta = %+v", wholeMeta, meta)
			}
			if string(raw) != tc.body {
				t.Fatalf("whole-file read returned %q, want the file's bytes %q", raw, tc.body)
			}
		})
	}
}

// TestReadFileWindowAgreesWithWholeFileReadOnALargeFile re-runs every golden
// case on a body padded past readWindowScanFloor, so the same windows are
// answered from a file big enough to scan, and compares the offset/limit entry
// with the whole-file entry. The pad lands after the rows the case is about, so
// every window that stops before the file's end answers exactly as it did on the
// unpadded body — a case whose body had no trailing newline simply merges into
// the pad, and the differential still holds because both entries read the same
// file. The exact rows are pinned by TestReadFileWindowGoldenRows instead.
func TestReadFileWindowAgreesWithWholeFileReadOnALargeFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	const padRow = "pad row after the interesting part\n"
	for _, tc := range readFileWindowGolden {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := tc.body + strings.Repeat(padRow, readWindowScanFloor/len(padRow))
			path := filepath.Join(t.TempDir(), "fixture.txt")
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			got, err := env.ReadFileCtx(t.Context(), path, tc.off, tc.lim)
			if err != nil {
				t.Fatalf("offset/limit read: %v", err)
			}
			whole, raw, _, err := env.ReadFileRichAndBytesCtx(t.Context(), path, tc.off, tc.lim)
			if err != nil {
				t.Fatalf("whole-file read: %v", err)
			}
			if got != whole {
				t.Fatalf("offset/limit read = %q, whole-file read = %q", got, whole)
			}
			if len(raw) != len(body) {
				t.Fatalf("whole-file read returned %d bytes, want the file's %d", len(raw), len(body))
			}
		})
	}
}

// TestReadFileWindowAgreesAcrossScanBufferEdges drives the differential over
// bodies positioned around a scan buffer's edge, where a line, a newline or a
// CR/LF pair straddles it. A scanner that mishandled a boundary would agree
// with the whole-file read on short fixtures and diverge here. The sizes are
// written against readWindowScanFloor because this file cannot name the
// implementation's buffer.
func TestReadFileWindowAgreesAcrossScanBufferEdges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	pad := func(n int) string { return strings.Repeat("x", n) }
	bodies := map[string]string{
		"newline after a long line":       pad(readWindowScanFloor) + "\nsecond\nthird\n",
		"CRLF after a long line":          pad(readWindowScanFloor) + "\r\nsecond\n",
		"newline at the floor":            pad(readWindowScanFloor-1) + "\nsecond\n",
		"many short rows over the floor":  strings.Repeat("row\n", readWindowScanFloor/4),
		"long row then rows":              pad(readWindowScanFloor-1) + "\r\n" + "second\n",
		"unterminated long tail":          "first\n" + pad(readWindowScanFloor),
		"CRLF and bare CR over the floor": strings.Repeat("ab\r\ncd\r", readWindowScanFloor/8),
	}
	windows := []struct {
		name string
		off  int
		lim  int
	}{
		{"first rows", 1, 3},
		{"middle", 5, 3},
		{"whole default", 1, DefaultReadLines},
		{"past the end", 1 << 20, 3},
	}
	for bodyName, body := range bodies {
		path := filepath.Join(t.TempDir(), "boundary.txt")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", bodyName, err)
		}
		for _, w := range windows {
			off, lim := w.off, w.lim
			want, _, _, err := env.ReadFileRichAndBytesCtx(t.Context(), path, &off, &lim)
			if err != nil {
				t.Fatalf("%s / %s: whole-file read: %v", bodyName, w.name, err)
			}
			got, err := env.ReadFileCtx(t.Context(), path, &off, &lim)
			if err != nil {
				t.Fatalf("%s / %s: offset/limit read: %v", bodyName, w.name, err)
			}
			if got != want {
				t.Fatalf("%s / %s: offset/limit read diverged\n got  = %q\n want = %q",
					bodyName, w.name, truncateForReport(got), truncateForReport(want))
			}
		}
	}
}

// truncateForReport keeps a divergence message readable when the bodies above
// run to tens of kilobytes.
func truncateForReport(s string) string {
	const keep = 160
	if len(s) <= keep {
		return s
	}
	return s[:keep] + "…"
}

// TestReadFileWindowAgreesOnAMixedFile walks a deterministic pseudo-random file
// — CRLF, bare CR, LF and bytes that are not UTF-8 mixed together — through
// many windows, so numbering and termination are checked at offsets nobody
// hand-picked.
func TestReadFileWindowAgreesOnAMixedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	var sb strings.Builder
	seed := uint32(0x9e3779b9)
	for sb.Len() < readWindowScanFloor {
		seed ^= seed << 13
		seed ^= seed >> 17
		seed ^= seed << 5
		switch seed % 9 {
		case 0:
			sb.WriteString("\r\n")
		case 1:
			sb.WriteString("\n")
		case 2:
			sb.WriteString("\r")
		case 3:
			sb.WriteString("\xff")
		case 4:
			sb.WriteString("")
		default:
			sb.WriteString("some line text")
		}
	}
	path := filepath.Join(dir, "mixed.txt")
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write mixed.txt: %v", err)
	}
	for _, w := range []struct{ off, lim int }{
		{1, 1}, {1, 2}, {1, 3}, {2, 1}, {3, 5}, {17, 4}, {1, 2000}, {50, 50}, {1000, 1},
	} {
		off, lim := w.off, w.lim
		want, _, _, werr := env.ReadFileRichAndBytesCtx(t.Context(), path, &off, &lim)
		got, gerr := env.ReadFileCtx(t.Context(), path, &off, &lim)
		if (werr == nil) != (gerr == nil) {
			t.Fatalf("offset=%d limit=%d: offset/limit err = %v, whole-file err = %v", w.off, w.lim, gerr, werr)
		}
		if werr != nil {
			continue
		}
		if got != want {
			t.Fatalf("offset=%d limit=%d: offset/limit read diverged\n got  = %q\n want = %q",
				w.off, w.lim, truncateForReport(got), truncateForReport(want))
		}
	}
}

// TestReadFileWindowKeepsTheTruncationInputIdentical pins that a large multi-line
// read stops cleanly at DefaultReadMaxBytes on a line boundary and agrees
// byte-for-byte (and meta-for-meta) between ReadFileRichCtx and
// ReadFileRichAndBytesCtx.
func TestReadFileWindowKeepsTheTruncationInputIdentical(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	body := strings.Repeat("some source line of moderate length\n", 5000)
	path := filepath.Join(dir, "many.txt")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write many.txt: %v", err)
	}
	off, lim := 1, DefaultReadLines
	want, _, wantMeta, err := env.ReadFileRichAndBytesCtx(t.Context(), path, &off, &lim)
	if err != nil {
		t.Fatalf("whole-file read: %v", err)
	}
	got, gotMeta, err := env.ReadFileRichCtx(t.Context(), path, &off, &lim)
	if err != nil {
		t.Fatalf("offset/limit read: %v", err)
	}
	if got != want {
		t.Fatalf("offset/limit read diverged from the whole-file read over %d rows", 5000)
	}
	if gotMeta != wantMeta {
		t.Fatalf("meta diverged: got=%+v want=%+v", gotMeta, wantMeta)
	}
	if !gotMeta.Truncated || gotMeta.TruncatedBy != "chars" || gotMeta.StartLine != 1 || gotMeta.EndLine >= DefaultReadLines || gotMeta.TotalLines != 5000 {
		t.Fatalf("gotMeta = %+v", gotMeta)
	}
	if len(got) > DefaultReadMaxBytes+512 {
		t.Fatalf("output len = %d, want <= %d", len(got), DefaultReadMaxBytes+512)
	}
}

// numberLinesGolden pins NumberLines' numbered-row contract: 1-based line
// numbers, CRLF line endings, explicit offsets and limits (including nil
// bounds), empty input, and offsets past the end of the text. Expectations
// are explicit values, so a change to the formatter cannot drift silently.
var numberLinesGolden = []struct {
	name string
	text string
	off  *int
	lim  *int
	want string
}{
	{"lone CR at end", "a\r", new(1), new(10), "1\ta\r\n"},
	{"lone CR at end offset2", "a\r", new(2), new(10), ""},
	{"CRLF single", "a\r\n", new(1), new(10), "1\ta\n"},
	{"CRLF two rows", "a\r\nb\r\n", new(1), new(10), "1\ta\n2\tb\n"},
	{"CRLF offset 2", "a\r\nb\r\n", new(2), new(10), "2\tb\n"},
	{"CRLF window 1", "a\r\nb\r\nc\r\n", new(2), new(1), "2\tb\n"},
	{"empty", "", new(1), new(10), "1\t\n"},
	{"only newline", "\n", new(1), new(10), "1\t\n"},
	{"nil offset and limit", "a", nil, nil, "1\ta\n"},
	{"offset past single line", "a\n", new(2), new(10), ""},
	{"offset past end with nil limit", "a\nb", new(5), nil, ""},
	{"trailing blanks", "a\n\n\n", new(1), new(10), "1\ta\n2\t\n3\t\n"},
	{"mixed endings", "a\r\nb\nc\r\n", new(1), new(10), "1\ta\n2\tb\n3\tc\n"},
	{"mixed endings window", "a\r\nb\nc", new(2), new(1), "2\tb\n"},
	{"CR mid line", "a\rb\nc", new(1), new(10), "1\ta\rb\n2\tc\n"},
	{"no trailing newline", "a\nb", new(2), new(10), "2\tb\n"},
}

// TestNumberLinesMatchesGolden pins the line-numbering contract against the
// golden table's explicit expectations.
func TestNumberLinesMatchesGolden(t *testing.T) {
	for _, tc := range numberLinesGolden {
		if got := NumberLines(tc.text, tc.off, tc.lim); got != tc.want {
			t.Errorf("%s: NumberLines(%q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
	}
}

// TestReadFileWindowMatchesWindowedContract confirms the read_file path still
// numbers from the requested offset and stops at the limit, on a file large
// enough that the window sits far from both ends.
func TestReadFileWindowMatchesWindowedContract(t *testing.T) {
	var sb strings.Builder
	for range 5000 {
		sb.WriteString("row\n")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rows.txt"), []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write rows.txt: %v", err)
	}
	env := NewLocalExecutionEnvironment(dir)

	offset, limit := 2500, 3
	got, meta, err := env.ReadFileRichCtx(t.Context(), "rows.txt", &offset, &limit)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := "2500\trow\n2501\trow\n2502\trow\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("window = %q, want %q", got, want)
	}
	if meta.StartLine != 2500 || meta.EndLine != 2502 || meta.TotalLines != 5000 || meta.Truncated {
		t.Fatalf("meta = %+v, want 2500..2502 of 5000 untruncated", meta)
	}
}

// TestReadWindowReportsCancellationNotAStall is the low finding's regression:
// armStreamDeadline ends a blocked read by yanking the handle's deadline to
// now, so a cancelled windowed read of a pollable handle arrives at
// readWindowErr as os.ErrDeadlineExceeded. Without a context check first, that
// cancellation is reported as "stream read stalled" — a stall the caller never
// hit.
func TestReadWindowReportsCancellationNotAStall(t *testing.T) {
	t.Parallel()
	src := newSignalingDeadlineReader()
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, _, err := readNumberedWindowCtx(ctx, "big.log", "big.log", src, 4<<20, new(1), new(2))
		done <- err
	}()
	// Cancel the call once its read is parked. The deadline watcher inside
	// readNumberedWindowCtx yanks the handle's deadline, which releases the
	// read with the poller's timeout.
	select {
	case <-src.reading:
	case err := <-done:
		t.Fatalf("windowed read returned %v before reading", err)
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled windowed read = %v, want context.Canceled", err)
		}
		if errors.Is(err, errGrepStreamStalled) {
			t.Fatalf("cancelled windowed read reported a stall: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled windowed read never returned")
	}
}

// TestReadWindowStillReportsAGenuineStall pins the other half: a deadline that
// fired with a live context is a real stall and must keep the shared stall
// error, or the context check above would have silenced the bound it protects.
// The reader hands back the head and then the poller's timeout, so the error
// arrives on the scan's own read, the same place a stalled scan reports it.
func TestReadWindowStillReportsAGenuineStall(t *testing.T) {
	t.Parallel()
	src := &scriptedReader{steps: []scriptedStep{
		{data: []byte("first line\n")},
		{err: os.ErrDeadlineExceeded},
	}}
	_, _, err := readNumberedWindowCtx(context.Background(), "big.log", "big.log", src, 4<<20, new(1), new(2))
	if !errors.Is(err, errGrepStreamStalled) {
		t.Fatalf("windowed read whose deadline fired with a live context = %v, want the stall error", err)
	}
}

// scriptedStep is one Read result: bytes, an error, or both.
type scriptedStep struct {
	data []byte
	err  error
}

// scriptedReader plays back Read results in order, so a test can put an error
// exactly where it matters. A real file's *os.File never returns data and an
// error together; a wrapped afero handle or another reader can, and the
// whole-file path surfaces such an error through io.ReadAll while the scanner
// used to drop it.
type scriptedReader struct {
	steps []scriptedStep
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if len(r.steps) == 0 {
		return 0, io.EOF
	}
	step := r.steps[0]
	r.steps = r.steps[1:]
	return copy(p, step.data), step.err
}

// TestReadWindowKeepsAnErrorReturnedWithData is the other low finding's
// regression: a Read that returns n > 0 with a non-EOF error must surface that
// error rather than report a clean EOF over a window cut short by it.
func TestReadWindowKeepsAnErrorReturnedWithData(t *testing.T) {
	t.Parallel()
	boom := errors.New("backing store failed mid-read")
	// The head read consumes the first step cleanly, so the failing read is one
	// the scanner's own refill performs: the last bytes of the file arrive with
	// a non-EOF error, and the error must not be dropped.
	src := &scriptedReader{steps: []scriptedStep{
		{data: []byte(strings.Repeat("row\n", 8))},
		{data: []byte(strings.Repeat("row\n", 56)), err: boom},
	}}
	_, _, err := readNumberedWindowCtx(context.Background(), "big.log", "big.log", src, 4<<20, new(1), new(100))
	if !errors.Is(err, boom) {
		t.Fatalf("windowed read over a reader that fails with its data = %v, want %v", err, boom)
	}
}

// TestReadWindowEndsCleanlyOnDataWithEOF pins the case the fix must not break: a
// reader that returns its final bytes together with io.EOF still ends the window
// cleanly, as io.ReadAll's callers rely on.
func TestReadWindowEndsCleanlyOnDataWithEOF(t *testing.T) {
	t.Parallel()
	body := "first\nsecond\nthird\n"
	src := &scriptedReader{steps: []scriptedStep{
		{data: []byte(body[:12])},
		{data: []byte(body[12:]), err: io.EOF},
	}}
	got, meta, err := readNumberedWindowCtx(context.Background(), "big.log", "big.log", src, 4<<20, new(1), new(2))
	if err != nil {
		t.Fatalf("windowed read of a reader ending with data+EOF: %v", err)
	}
	off, lim := 1, 2
	if want := NumberLines(body, &off, &lim); !strings.HasPrefix(got, want) {
		t.Fatalf("window = %q, want %q", got, want)
	}
	if meta.StartLine != 1 || meta.EndLine != 2 || meta.TotalLines != 0 {
		t.Fatalf("meta = %+v, want StartLine=1 EndLine=2 TotalLines=0", meta)
	}
}

// countRemainingLinesReference is the retired per-line loop, kept as the
// differential oracle: count newlines without inspecting bytes for NUL, adding
// one for a final unterminated line. inLine says the window stopped partway
// through a line (its terminator has not been seen).
func countRemainingLinesReference(ctx context.Context, pending *[]byte, refill func() (bool, error), inLine bool) (int, error) {
	count := 0
	sawBytes := inLine
	for {
		cur := *pending
		if len(cur) > 0 {
			sawBytes = true
			pos := 0
			for {
				i := bytes.IndexByte(cur[pos:], '\n')
				if i < 0 {
					break
				}
				count++
				pos += i + 1
				sawBytes = false
			}
			if pos < len(cur) {
				sawBytes = true
			}
			*pending = nil
		}
		ok, err := refill()
		if err != nil {
			return 0, err
		}
		if !ok {
			if sawBytes {
				count++
			}
			return count, nil
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

// countRemainingInChunks feeds countRemainingLines an initial pending slice and
// a refill over chunks, the shape the scanners hand it after their window.
func countRemainingInChunks(t *testing.T, count func(context.Context, *[]byte, func() (bool, error), bool) (int, error), initial []byte, chunks [][]byte, inLine bool) (int, error) {
	t.Helper()
	pending := initial
	next := 0
	refill := func() (bool, error) {
		if next >= len(chunks) {
			return false, nil
		}
		pending = chunks[next]
		next++
		return true, nil
	}
	return count(t.Context(), &pending, refill, inLine)
}

// TestCountRemainingLinesMatchesRetiredLoop is the differential for the
// bytes.Count rewrite: every body is counted through both loops at every chunk
// size, with and without a line already in flight. The bodies pin the boundary
// rules the loop must keep: a newline ends its line, a final unterminated
// fragment is one more line, and an empty tail is no line at all.
func TestCountRemainingLinesMatchesRetiredLoop(t *testing.T) {
	t.Parallel()
	bodies := []string{
		"",
		"a",
		"a\n",
		"\n",
		"\n\n",
		"a\nb",
		"a\nb\n",
		"a\nb\nc",
		"a\r\nb\r\n",
		"row\nrow\nrow\n",
		"row\nrow\nrow",
		"trailing blank\n\n\n",
		"no newline at all but long enough to cross chunks",
		"first\nsecond\nthird\nfourth\nfifth\n",
	}
	chunkSizes := []int{1, 2, 3, 5, 7, 64, 1 << 20}
	for _, body := range bodies {
		for _, size := range chunkSizes {
			var chunks [][]byte
			for rest := []byte(body); len(rest) > 0; {
				n := min(size, len(rest))
				chunks = append(chunks, rest[:n])
				rest = rest[n:]
			}
			for _, inLine := range []bool{false, true} {
				for _, initial := range [][]byte{nil, []byte("head of a line")} {
					got, gotErr := countRemainingInChunks(t, countRemainingLines, initial, chunks, inLine)
					want, wantErr := countRemainingInChunks(t, countRemainingLinesReference, initial, chunks, inLine)
					if (gotErr == nil) != (wantErr == nil) || got != want {
						t.Errorf("body=%q chunk=%d inLine=%v initial=%q: got (%d, %v), want (%d, %v)",
							body, size, inLine, initial, got, gotErr, want, wantErr)
					}
				}
			}
		}
	}
}

// TestCountRemainingLinesPropagatesRefillFailure pins the error arm both loops
// share: a refill failure is reported, not counted as EOF.
func TestCountRemainingLinesPropagatesRefillFailure(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("refill-sentinel")
	pending := []byte("partial")
	refill := func() (bool, error) { return false, sentinel }
	if _, err := countRemainingLines(t.Context(), &pending, refill, false); !errors.Is(err, sentinel) {
		t.Fatalf("refill failure = %v, want sentinel", err)
	}
}

// BenchmarkCountRemainingLines prices the post-window newline count of a
// two-megabyte file: the shape a bounded read of a file at or below
// ReadTotalLinesScanCap pays when it stops before EOF.
func BenchmarkCountRemainingLines(b *testing.B) {
	const (
		row   = "a representative row of text\n"
		chunk = readWindowChunk
	)
	body := bytes.Repeat([]byte(row), (2<<20)/len(row))
	chunks := make([][]byte, 0, (len(body)+chunk-1)/chunk)
	for rest := body; len(rest) > 0; {
		n := min(chunk, len(rest))
		chunks = append(chunks, rest[:n])
		rest = rest[n:]
	}
	run := func(b *testing.B, count func(context.Context, *[]byte, func() (bool, error), bool) (int, error)) {
		b.Helper()
		b.ReportAllocs()
		b.SetBytes(int64(len(body)))
		for i := 0; i < b.N; i++ {
			pending := []byte(nil)
			next := 0
			refill := func() (bool, error) {
				if next >= len(chunks) {
					return false, nil
				}
				pending = chunks[next]
				next++
				return true, nil
			}
			if _, err := count(context.Background(), &pending, refill, false); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("bytes_count", func(b *testing.B) { run(b, countRemainingLines) })
	b.Run("retired", func(b *testing.B) { run(b, countRemainingLinesReference) })
}

// TestScanLineWindowMatchesNumberLinesBytes is the scanner's own differential:
// every fixture is rendered twice, once by the scanner and once by
// renderTextReadRich over the whole fixture, and the two must agree byte for
// byte (and meta for meta).
func TestScanLineWindowMatchesNumberLinesBytes(t *testing.T) {
	t.Parallel()
	fixtures := readWindowScannerFixtures()
	windows := readWindowScannerWindows()
	for _, f := range fixtures {
		for _, w := range windows {
			off, lim := w.offset, w.limit
			want, wantMeta, werr := renderTextReadRich("fixture.txt", []byte(f.body), &off, &lim)
			got, gotMeta, err := scanLineWindowRich(t.Context(), strings.NewReader(f.body), int64(len(f.body)), "fixture.txt", nil, &off, &lim)
			if err != nil {
				t.Errorf("%s offset=%d limit=%d: scanner error %v (whole err=%v)", f.name, w.offset, w.limit, err, werr)
				continue
			}
			if got != want {
				t.Errorf("%s offset=%d limit=%d:\n scanner = %q\n want    = %q", f.name, w.offset, w.limit, got, want)
			}
			if gotMeta != wantMeta {
				t.Errorf("%s offset=%d limit=%d:\n scanner meta = %+v\n want meta    = %+v", f.name, w.offset, w.limit, gotMeta, wantMeta)
			}
		}
	}
}

// readWindowScannerFixtures are the bodies the scanner differential runs over.
// They live in a helper so the ReadFileCtx differential below drives exactly the
// same set with the threshold at 0.
func readWindowScannerFixtures() []struct {
	name string
	body string
} {
	return []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"only newline", "\n"},
		{"only CRLF", "\r\n"},
		{"single line no newline", "a"},
		{"single line LF", "a\n"},
		{"single line CRLF", "a\r\n"},
		{"lone CR at end", "a\r"},
		{"CR mid line", "a\rb\nc"},
		{"CR then CRLF", "a\r\r\n"},
		{"empty CRLF line at end", "a\r\n\r\n"},
		{"trailing blank lines", "a\n\n\n"},
		{"two rows CRLF", "a\r\nb\r\n"},
		{"mixed endings", "a\r\nb\nc\r\n"},
		{"no trailing newline", "a\nb"},
		{"CRLF without final terminator", "a\r\nb\r"},
		{"non-UTF-8 bytes", "caf\xe9 \xff\xfe line\nsecond \x80 line\n"},
		{"non-UTF-8 last line", "ok\n\xff\xfe\xfd"},
		{"blank first line", "\nsecond\nthird\n"},
		{"long line over one chunk", strings.Repeat("x", 3*readWindowChunk) + "\ntail\n"},
		{"many lines", strings.Repeat("row\n", 500)},
		{"line exactly a chunk", strings.Repeat("y", readWindowChunk) + "\nz\n"},
		{"CRLF splits on the chunk edge", strings.Repeat("x", readWindowChunk-1) + "\r\nsecond\n"},
	}
}

// readWindowScannerWindows are the windows the scanner differential requests.
func readWindowScannerWindows() []struct{ offset, limit int } {
	return []struct{ offset, limit int }{
		{1, 1}, {1, 2}, {1, 10}, {1, DefaultReadLines},
		{2, 1}, {2, 10}, {3, 2},
		{1, 500}, {500, 1}, {501, 3}, {999, 1}, {1000, 1}, {1001, 1},
	}
}

// TestReadFileWindowForcesTheScanOnSmallFixtures is where readWindowWholeBelow's
// override earns its keep. The variable is what keeps a small file on the
// whole-file path, so setting it to 0 makes every fixture scan — the same
// fixtures and windows as the scanner differential above, but through
// ReadFileCtx, which no other small-fixture test reaches.
//
// Not parallel: readWindowWholeBelow is package-wide.
func TestReadFileWindowForcesTheScanOnSmallFixtures(t *testing.T) {
	orig := readWindowWholeBelow
	readWindowWholeBelow = 0
	t.Cleanup(func() { readWindowWholeBelow = orig })

	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	for _, f := range readWindowScannerFixtures() {
		path := filepath.Join(t.TempDir(), "fixture.txt")
		if err := os.WriteFile(path, []byte(f.body), 0o644); err != nil {
			t.Fatalf("%s: write fixture: %v", f.name, err)
		}
		for _, w := range readWindowScannerWindows() {
			off, lim := w.offset, w.limit
			want, _, wantMeta, werr := env.ReadFileRichAndBytesCtx(t.Context(), path, &off, &lim)
			got, gotMeta, err := env.ReadFileRichCtx(t.Context(), path, &off, &lim)
			if err != nil {
				t.Errorf("%s offset=%d limit=%d: ReadFileRichCtx error %v (whole err=%v)", f.name, w.offset, w.limit, err, werr)
				continue
			}
			if got != want {
				t.Errorf("%s offset=%d limit=%d: scanned entry diverged\n got  = %q\n want = %q", f.name, w.offset, w.limit, got, want)
			}
			if gotMeta != wantMeta {
				t.Errorf("%s offset=%d limit=%d: scanned meta diverged\n got  = %+v\n want = %+v", f.name, w.offset, w.limit, gotMeta, wantMeta)
			}
		}
	}
}

// TestScanLineWindowHeadIsScannedFirst pins that the head bytes a windowed read
// consumes before the scanner are continued from, not treated as a separate
// input: a fixture whose first bytes arrive as head renders the same window.
func TestScanLineWindowHeadIsScannedFirst(t *testing.T) {
	t.Parallel()
	body := "first\nsecond\r\nthird"
	off, lim := 1, 3
	want, wantMeta, _ := renderTextReadRich("fixture.txt", []byte(body), &off, &lim)
	head := body[:4] // "firs", splitting the first line
	got, gotMeta, err := scanLineWindowRich(t.Context(), strings.NewReader(body[len(head):]), int64(len(body)), "fixture.txt", []byte(head), &off, &lim)
	if err != nil {
		t.Fatalf("scanner with head: %v", err)
	}
	if got != want || gotMeta != wantMeta {
		t.Fatalf("scanner with head = (%q, %+v), want (%q, %+v)", got, gotMeta, want, wantMeta)
	}
}

// TestScanLineWindowRefusesANULByteItScans pins where the binary refusal sits:
// on the bytes the scan consumes. A NUL the read never reaches — one past the
// window's last line — is not read, so it cannot refuse; a NUL inside what the
// scan walks does.
func TestScanLineWindowRefusesANULByteItScans(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		off  int
		lim  int
	}{
		{"NUL in the first line", "bad\x00first\nsecond\n", 1, 2},
		{"NUL in the last line read", "first\nsecond\nbad\x00tail\n", 1, 3},
		{"NUL in a skipped line", "skip\x00me\nsecond\nthird\n", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := scanLineWindowRich(t.Context(), strings.NewReader(tc.body), int64(len(tc.body)), "fixture.txt", nil, &tc.off, &tc.lim); err == nil {
				t.Fatalf("scanner accepted a scanned NUL: %q", tc.body)
			}
		})
	}
	// A NUL past the window is never scanned, since the scan stops at the
	// window's last line. This is the window-scoped refusal the package
	// documents at readWindowWholeBelow.
	body := "first\nsecond\nthird\n" + strings.Repeat("text\n", 10) + "bad\x00tail\n"
	if _, _, err := scanLineWindowRich(t.Context(), strings.NewReader(body), int64(len(body)), "fixture.txt", nil, new(1), new(2)); err != nil {
		t.Fatalf("scanner refused a window that ends before the file's NUL: %v", err)
	}
}

// readWindowNULFloor is the size a fixture must exceed for a bounded read to
// scan it rather than load it. It is a literal (128 KiB) rather than the
// implementation's readWindowWholeBelow, so this test keeps failing for its own
// reason if that threshold moves: the fixture is built against the size the
// contract names, not against the constant a regression could lower.
const readWindowNULFloor = 128 << 10

// TestReadFileWindowScopesTheBinaryRefusal pins the decision read_window.go's
// readWindowWholeBelow comment states: above the whole-file threshold the NUL
// refusal covers only the bytes the read scans, so a NUL past the window comes
// back as text, while a NUL in or before the window still refuses. At or below
// the threshold the read loads the whole file, so a NUL anywhere in it — even
// one past the requested window — still refuses.
//
// The fixtures are text rows with a NUL tail, never a sparse file: a hole reads
// back as NULs, which would refuse for the wrong reason and make the "returns
// rows" case pass while proving nothing.
func TestReadFileWindowScopesTheBinaryRefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	const row = "ordinary text row of a large log file\n"
	pad := strings.Repeat(row, readWindowNULFloor/len(row)+1)
	if len(pad) <= readWindowNULFloor {
		t.Fatalf("pad is %d bytes, want past the %d-byte whole-file threshold", len(pad), readWindowNULFloor)
	}

	write := func(t *testing.T, name, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	read := func(t *testing.T, path string, off, lim int) (string, error) {
		t.Helper()
		return env.ReadFileCtx(t.Context(), path, &off, &lim)
	}
	// mustRefuseBinary asserts the read was refused for a NUL byte, by the
	// sentinel rather than the wording, so the diagnostic can be reworded
	// without this test following it.
	mustRefuseBinary := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, errReadBinaryFile) {
			t.Fatalf("read = %v, want the binary-file refusal", err)
		}
	}

	t.Run("NUL past the window returns the rows", func(t *testing.T) {
		t.Parallel()
		path := write(t, "nul-tail.log", pad+"binary\x00tail\n")
		off, lim := 1, 2
		got, meta, err := env.ReadFileRichCtx(t.Context(), path, &off, &lim)
		if err != nil {
			t.Fatalf("windowed read of a file whose NUL is past the window: %v", err)
		}
		want := NumberLines(pad+"binary\x00tail\n", &off, &lim)
		if !strings.HasPrefix(got, want) {
			t.Fatalf("window = %q, want %q", got, want)
		}
		if meta.StartLine != 1 || meta.EndLine != 2 || meta.TotalLines == 0 {
			t.Fatalf("meta = %+v, want StartLine=1 EndLine=2 TotalLines>0", meta)
		}
	})

	t.Run("NUL inside the window refuses", func(t *testing.T) {
		t.Parallel()
		path := write(t, "nul-window.log", "first\nbinary\x00line\n"+pad)
		_, err := read(t, path, 1, 2)
		mustRefuseBinary(t, err)
	})

	t.Run("NUL before the window refuses", func(t *testing.T) {
		t.Parallel()
		path := write(t, "nul-before.log", "binary\x00line\nsecond\n"+pad)
		_, err := read(t, path, 3, 1)
		mustRefuseBinary(t, err)
	})

	t.Run("NUL past the window still refuses at or below the threshold", func(t *testing.T) {
		t.Parallel()
		// Well under readWindowNULFloor, so the whole-file path runs and its
		// NUL check covers every byte — including the one past line 2.
		path := write(t, "small-nul-tail.log", "first\nsecond\nbinary\x00tail\n")
		_, err := read(t, path, 1, 2)
		mustRefuseBinary(t, err)
	})
}
