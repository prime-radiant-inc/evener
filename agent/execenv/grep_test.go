package execenv

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/internal/testwait"
)

// TestGrepPassesRipgrepArgsAsArgv pins the fix for the Windows cmd.exe quoting
// finding: Grep must hand ripgrep a real argument vector, never a shell command
// string. ExecCommand on Windows runs its line through cmd.exe, where POSIX
// single quotes are ordinary text and '&' stays a command separator and '%VAR%'
// still expands. With ExecArgv there is no shell on any platform, so no byte of
// the pattern, directory, or glob filter can ever be active.
//
// The same table also pins that this portability fix did not disturb the POSIX
// rendering callers still rely on (round two's disposition: shellquote.Literal
// leaves non-ASCII bytes bare).
func TestGrepPassesRipgrepArgsAsArgv(t *testing.T) {
	t.Parallel()
	const rgPath = "/fixture/rg"
	cases := []struct {
		name    string
		pattern string
		path    string
		glob    string
		// posix is shellquote.Literal's current rendering of pattern; it must
		// not move. "%VAR%" is deliberately left bare by the allow-list (which
		// is exactly why cmd.exe used to expand it).
		posix string
	}{
		{
			name:    "cmd command separator",
			pattern: "foo&whoami",
			posix:   `'foo&whoami'`,
		},
		{
			name:    "cmd variable expansion",
			pattern: "%VAR%",
			posix:   "%VAR%",
		},
		{
			name:    "cmd pipe and redirects with glob",
			pattern: "a|b>c<d",
			glob:    "*.go",
			posix:   `'a|b>c<d'`,
		},
		{
			name:    "ordinary accented path",
			pattern: "needle",
			path:    "café",
			posix:   "needle",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rec := &grepArgvRecorder{}
			env := NewLocalExecutionEnvironment(root)
			env.EnvPolicy = EnvPolicyNone
			env.commandFactory = rec
			env.lookPath = func(name string) (string, error) {
				if name != "rg" {
					t.Fatalf("unexpected lookup %q", name)
				}
				return rgPath, nil
			}

			if _, err := env.Grep(context.Background(), tc.pattern, tc.path, tc.glob, false, 0, ""); err != nil {
				t.Fatalf("Grep: %v", err)
			}

			// The Windows-relevant property: Grep never builds a shell command
			// string, so cmd.exe has nothing to parse on any platform.
			if len(rec.shellCommands) != 0 {
				t.Fatalf("Grep ran through a shell: %q", rec.shellCommands)
			}
			// The rg arm also runs rg --files listings to count the over-cap
			// files its note discloses (#4574 round 5), so the pin is the one
			// call that carries the search pattern.
			var search []string
			for _, call := range rec.argvAll {
				if call[0] != rgPath {
					t.Fatalf("Grep runtime invoked %q, want %q", call[0], rgPath)
				}
				if slices.Contains(call[1:], tc.pattern) {
					if search != nil {
						t.Fatalf("Grep handed ripgrep the pattern twice: %q", rec.argvAll)
					}
					search = call[1:]
				}
			}
			if search == nil {
				t.Fatalf("Grep runtime = argv calls %d, want a search call carrying %q for %q", len(rec.argvAll), tc.pattern, rgPath)
			}

			// The raw bytes reach ripgrep as discrete, byte-identical argv
			// elements; nothing is quoted, split, or expanded.
			if !slices.Contains(search, tc.pattern) {
				t.Fatalf("pattern not delivered as one argv element: %q in %q", tc.pattern, search)
			}
			if tc.glob != "" && !slices.Contains(search, tc.glob) {
				t.Fatalf("glob filter not delivered as one argv element: %q in %q", tc.glob, search)
			}
			if tc.path != "" {
				dir := filepath.Join(root, tc.path)
				if !slices.Contains(search, dir) {
					t.Fatalf("directory not delivered as one argv element: %q in %q", dir, search)
				}
			}
			// No POSIX-quoted rendering of the metacharacter-bearing tokens can
			// appear anywhere in the vector.
			if quoted := shellquote.Literal(tc.pattern); quoted != tc.pattern && slices.Contains(search, quoted) {
				t.Fatalf("POSIX-quoted pattern reached the argument vector: %q", quoted)
			}

			// The POSIX rendering itself is unchanged.
			if got := shellquote.Literal(tc.pattern); got != tc.posix {
				t.Fatalf("shellquote.Literal(%q) = %q, want %q", tc.pattern, got, tc.posix)
			}
			if got := shellquote.Literal("café"); got != "café" {
				t.Fatalf("shellquote.Literal(accented) = %q, want it left bare", got)
			}
		})
	}
}

// grepArgvRecorder records which command-runtime entry point Grep chose. Shell
// records the rendered command line (a failure for Grep); Argv records the
// program name and argument vector.
type grepArgvRecorder struct {
	shellCommands []string
	argvCalls     int
	argvName      string
	argvArgs      []string
	// argvAll holds every argv invocation's name and arguments, in order:
	// the rg arm legitimately makes more than one call — its oversize
	// disclosure listings — and the quoting pins need the search call's
	// vector specifically.
	argvAll [][]string
}

func (r *grepArgvRecorder) Shell(command string) commandRuntime {
	r.shellCommands = append(r.shellCommands, command)
	return inertCommandRuntime{}
}

func (r *grepArgvRecorder) Argv(name string, args ...string) commandRuntime {
	r.argvCalls++
	r.argvName = name
	r.argvArgs = append([]string(nil), args...)
	r.argvAll = append(r.argvAll, append([]string{name}, args...))
	return inertCommandRuntime{}
}

// grepPathCase is one output mode's expected results for a tree holding one
// unusual filename beside "ok.md". A context search's result is its group of
// lines; the other modes give one result per file.
type grepPathCase struct {
	mode    string
	context int
	want    []string
}

// writePathTree lays out name beside an ordinary file, both holding a match
// between two context lines.
func writePathTree(t *testing.T, root, name string) {
	t.Helper()
	for _, file := range []string{name, "ok.md"} {
		writeTestFile(t, filepath.Join(root, file), "before\nneedle\nafter")
	}
}

// controlPathGrepCases are the results each output mode gives for a name
// holding a control character: it is written as a JSON string, so every line
// belongs to one result (#4154).
var controlPathGrepCases = []grepPathCase{
	{mode: "files_with_matches", want: []string{`"bad\nname.md"`, "ok.md"}},
	{mode: "content", want: []string{`"bad\nname.md":2:needle`, "ok.md:2:needle"}},
	{mode: "count", want: []string{`"bad\nname.md":1`, "ok.md:1"}},
	{mode: "content", context: 1, want: []string{
		`"bad\nname.md"-1-before` + "\n" + `"bad\nname.md":2:needle` + "\n" + `"bad\nname.md"-3-after`,
		"ok.md-1-before\nok.md:2:needle\nok.md-3-after",
	}},
}

// colonPathGrepCases are the same modes for a name holding a colon, which is
// ambiguous in "path:line:text" output (#4526).
var colonPathGrepCases = []grepPathCase{
	{mode: "files_with_matches", want: []string{`"a:1:b.md"`, "ok.md"}},
	{mode: "content", want: []string{`"a:1:b.md":2:needle`, "ok.md:2:needle"}},
	{mode: "count", want: []string{`"a:1:b.md":1`, "ok.md:1"}},
	{mode: "content", context: 1, want: []string{
		`"a:1:b.md"-1-before` + "\n" + `"a:1:b.md":2:needle` + "\n" + `"a:1:b.md"-3-after`,
		"ok.md-1-before\nok.md:2:needle\nok.md-3-after",
	}},
}

func checkPathGrep(t *testing.T, arm string, env *LocalExecutionEnvironment, dir string, cases []grepPathCase) {
	t.Helper()
	for _, tc := range cases {
		got, err := env.Grep(t.Context(), "needle", dir, "", false, 100, tc.mode, tc.context)
		if err != nil {
			t.Fatalf("%s: grep %s (context %d): %v", arm, tc.mode, tc.context, err)
		}
		// rg searches files in parallel, so results may come in either order.
		separator := "\n"
		if tc.context > 0 {
			separator = "\n--\n"
		}
		results := strings.Split(got, separator)
		slices.Sort(results)
		if !slices.Equal(results, tc.want) {
			t.Errorf("%s: grep %s (context %d) results = %q, want %q", arm, tc.mode, tc.context, results, tc.want)
		}
	}
}

// checkGrepPathArms runs the tree through the fallback and, when installed,
// ripgrep.
func checkGrepPathArms(t *testing.T, name string, cases []grepPathCase) {
	t.Helper()
	root := t.TempDir()
	writePathTree(t, root, name)
	fallback := NewLocalExecutionEnvironment(root)
	defer fallback.Cleanup()
	fallback.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	checkPathGrep(t, "fallback", fallback, root, cases)

	rg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("ripgrep not installed; cannot check the rg arm")
	}
	withRg := NewLocalExecutionEnvironment(root)
	defer withRg.Cleanup()
	withRg.lookPath = func(string) (string, error) { return rg, nil }
	checkPathGrep(t, "ripgrep", withRg, root, cases)
}

func TestGrepQuotesAControlCharacterPath(t *testing.T) {
	t.Parallel()
	checkGrepPathArms(t, "bad\nname.md", controlPathGrepCases)
}

func TestGrepQuotesAColonPath(t *testing.T) {
	t.Parallel()
	checkGrepPathArms(t, "a:1:b.md", colonPathGrepCases)
}

func TestSandboxGrepQuotesAControlCharacterPath(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	writePathTree(t, worktree, "bad\nname.md")
	checkPathGrep(t, "sandboxed", env, worktree, controlPathGrepCases)
}

func TestSandboxGrepQuotesAColonPath(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	writePathTree(t, worktree, "a:1:b.md")
	checkPathGrep(t, "sandboxed", env, worktree, colonPathGrepCases)
}

func TestQuoteControlPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, want string }{
		{"a\nb.md", `"a\nb.md"`},
		{"del\x7f.md", `"del\u007f.md"`},
		{"<b>&\a.md", `"<b>&\u0007.md"`},
		{"bad\xff\n.md", `"bad\xff\n.md"`},
	} {
		if got := QuoteControlPath(tc.path); got != tc.want {
			t.Errorf("QuoteControlPath(%q) = %s, want %s", tc.path, got, tc.want)
		}
	}
}

// Issue #4526: only a grep result's path is ambiguous when it holds a colon,
// so GrepPath quotes it. A glob match or directory entry keeps the ordinary
// one-line rendering: its output is a usable path with no following field, and
// quoting a drive letter or a colon in the search root would break it.
func TestGrepPathQuotesOnlyGrepColonPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, grep, oneLine string }{
		{"plain.md", "plain.md", "plain.md"},
		{"a:1:b.md", `"a:1:b.md"`, "a:1:b.md"},
		{`C:\repo\ok.md`, `"C:\\repo\\ok.md"`, `C:\repo\ok.md`},
		{"a\nb.md", `"a\nb.md"`, `"a\nb.md"`},
		{"é.md", "é.md", "é.md"},
	} {
		if got := GrepPath(tc.path); got != tc.grep {
			t.Errorf("GrepPath(%q) = %s, want %s", tc.path, got, tc.grep)
		}
		if got := OneLinePath(tc.path); got != tc.oneLine {
			t.Errorf("OneLinePath(%q) = %s, want %s", tc.path, got, tc.oneLine)
		}
	}
}

func TestPathHasControl(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{"a\nb": true, "a\rb": true, "a\x7f": true, "a\x00": true, "a\tb": false, "plain.md": false, "é.md": false} {
		if got := PathHasControl(path); got != want {
			t.Errorf("PathHasControl(%q) = %v, want %v", path, got, want)
		}
	}
}

// neverEndingSeeker is an injectable large-file source for the streaming
// scan: every Read hands over one window of matching text and the source
// never ends, so a test can watch the scan's windows happen and cancel it
// mid-scan. The reads counter is what makes the cancellation observable.
type neverEndingSeeker struct {
	window []byte
	reads  atomic.Int64
}

func (r *neverEndingSeeker) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return copy(p, r.window), nil
}

func (r *neverEndingSeeker) Seek(int64, int) (int64, error) { return 0, nil }

// A search cancelled while the streaming scan is mid-file must stop reading
// between windows and report the cancellation (#4574 round 5, medium 1:
// ordinary regular files take no read deadline, so without a check between
// windows a cancelled scan reads the whole file — and a continuously growing
// log scans indefinitely).
func TestGrepStreamScanStopsWhenCanceledMidScan(t *testing.T) {
	// Not parallel: stubGrepStreamWindowBytes swaps the package's window.
	stubGrepStreamWindowBytes(t, 16)
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	src := &neverEndingSeeker{window: []byte("needle line here\n")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.feedLargeFile(ctx, src)
		done <- err
	}()

	// Let the scan deliver a few windows, then cancel it.
	testwait.Until(t, "the streaming scan to read its first windows", func() bool { return src.reads.Load() >= 3 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled mid-scan stream = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled scan kept scanning: feedLargeFile never returned")
	}
}

// A search already cancelled when the scan starts reads nothing.
func TestGrepStreamScanRefusesACanceledSearch(t *testing.T) {
	// Not parallel: stubGrepStreamWindowBytes swaps the package's window.
	stubGrepStreamWindowBytes(t, 16)
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	src := &neverEndingSeeker{window: []byte("needle line here\n")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.feedLargeFile(ctx, src); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled-before-start scan = %v, want context.Canceled", err)
	}
	if src.reads.Load() != 0 {
		t.Fatalf("canceled scan read %d windows, want none", src.reads.Load())
	}
}

// cancelAfterChecksContext cancels itself once it has been asked checks times
// whether it is still live.
type cancelAfterChecksContext struct {
	context.Context
	cancel context.CancelFunc
	checks atomic.Int64
}

func (c *cancelAfterChecksContext) Err() error {
	if c.checks.Add(-1) == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

// The sandboxed named-file path must hand a cancellation that lands during
// the streaming scan back as the search's error, not convert it into
// successful empty output. With one-byte windows the scan asks once a byte, so
// the ten-thousandth check falls inside it.
func TestSandboxedGrepStreamSearchReturnsTheCancellationError(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes and stubGrepStreamWindowBytes swap
	// the package's cap and window.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	big := filepath.Join(worktree, "big.log")
	if err := os.WriteFile(big, bytes.Repeat([]byte("filler line\n"), 90_000), 0o600); err != nil {
		t.Fatal(err)
	}
	stubGrepMaxFileBytes(t, 64)
	stubGrepStreamWindowBytes(t, 1)

	inner, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &cancelAfterChecksContext{Context: inner, cancel: cancel}
	ctx.checks.Store(10_000)
	// Below Grep, whose timeout context would answer for this one.
	sfs := env.sandbox()
	defer sfs.release()
	if _, err := sfs.grepNativeStructured(ctx, "needle", big, "", false, 100, "content", 0, nil, env.ignoreMatcherCacheFor(), env.RootDir); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sandboxed stream search = %v, want context.Canceled", err)
	}
	if left := ctx.checks.Load(); left > 0 || left < -100 {
		t.Fatalf("the search made %d more checks after its cancellation, want it to stop there", -left)
	}
}

// The streaming scan admits an over-cap line by its length alone, never by
// where the read windows happen to fall: a matching line of exactly the read
// cap is searched at every window size, one a byte past it is searched at
// none, and a preceding newline — which shifts every window boundary —
// changes only the line's number, not whether it is searched (#4574 round 5,
// medium 4).
func TestGrepStreamAdmitsOverCapLinesByLengthNotAlignment(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes and stubGrepStreamWindowBytes swap
	// the package's cap and window.
	root := t.TempDir()
	atCap := "needle" + strings.Repeat("x", 64-len("needle"))
	pastCap := "needle" + strings.Repeat("x", 64-len("needle")+1)
	filler := strings.Repeat("plain line\n", 10)
	files := map[string]string{
		"atcap.log":   atCap + "\n" + filler,
		"pastcap.log": pastCap + "\n" + filler,
		"shift.log":   "\n" + atCap + "\n" + filler,
	}
	for name, content := range files {
		writeTestFile(t, filepath.Join(root, name), content)
	}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	stubGrepMaxFileBytes(t, 64)
	for _, window := range []int{8, 16, 32, 64, 65, 1000} {
		stubGrepStreamWindowBytes(t, window)
		got, err := env.Grep(t.Context(), "needle", filepath.Join(root, "atcap.log"), "", false, 100, "content")
		if err != nil {
			t.Fatalf("window %d: at-cap line: %v", window, err)
		}
		if want := "1:" + atCap; got != want {
			t.Errorf("window %d: at-cap matching line = %q, want %q", window, got, want)
		}
		got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pastcap.log"), "", false, 100, "content")
		if err != nil {
			t.Fatalf("window %d: past-cap line: %v", window, err)
		}
		entries, notes := searchresult.Split(got)
		if entries != "" {
			t.Errorf("window %d: past-cap matching line = %q, want it skipped at every window size", window, got)
		}
		if notes == "" {
			t.Errorf("window %d: past-cap matching line omitted the incompleteness note", window)
		}
	}
	for _, window := range []int{8, 1000} {
		stubGrepStreamWindowBytes(t, window)
		got, err := env.Grep(t.Context(), "needle", filepath.Join(root, "shift.log"), "", false, 100, "content")
		if err != nil {
			t.Fatalf("window %d: shifted line: %v", window, err)
		}
		if want := "2:" + atCap; got != want {
			t.Errorf("window %d: shifted at-cap matching line = %q, want %q: a preceding newline must not change admission", window, got, want)
		}
	}
}

// stubGrepStreamWindowBytes shrinks one window of the over-cap streaming
// search and restores it when the test ends, so a fixture-sized file forces
// the window boundaries the real cap meets only at megabytes.
func stubGrepStreamWindowBytes(t *testing.T, n int) {
	t.Helper()
	orig := grepStreamWindowBytes
	grepStreamWindowBytes = n
	t.Cleanup(func() { grepStreamWindowBytes = orig })
}

// A file named as the search target is a deliberate request, so one larger
// than the read cap is searched in bounded windows rather than skipped: its
// matches come back — from the first window to the last — while no read ever
// holds the file whole (#4574 round 4, MEDIUM: the capped read reported
// errGrepFileTooLarge and the named-file path swallowed it into an empty
// result, even when the very first line matched).
func TestGrepSearchesANamedOverCapFileInBoundedWindows(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	big := filepath.Join(root, "big.log")
	filler := bytes.Repeat([]byte("filler line padding\n"), 16<<20/len("filler line padding\n")+2)
	content := append(append([]byte("needle at the head\n"), filler...), []byte("needle at the tail\n")...)
	if err := os.WriteFile(big, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if len(content) <= grepMaxFileBytes {
		t.Fatalf("fixture is %d bytes, want more than the %d-byte cap", len(content), grepMaxFileBytes)
	}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	// The fixture must clear the real read cap, so each scan below walks the
	// whole ~16 MiB file: about 5s under the race detector on a quiet host,
	// twice that on a loaded CI shard. The 30s ordinary production default leaves no
	// margin there, so this test runs on a roomier budget through the
	// grepTimeout seam; grep_timeout_test.go pins the default's deadline
	// machinery.
	budget := 60 * time.Second
	env.grepTimeout = &budget

	tailLine := 2 + len(filler)/len("filler line padding\n")
	got, err := env.Grep(t.Context(), "needle", big, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	want := "1:needle at the head\n" + fmt.Sprintf("%d:needle at the tail", tailLine)
	if got != want {
		t.Fatalf("named over-cap file (content) = %q, want %q", got, want)
	}
	got, err = env.Grep(t.Context(), "needle", big, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	if want := "2"; got != want {
		t.Fatalf("named over-cap file (count) = %q, want %q", got, want)
	}
}

// The streaming window machinery must not change what the scan answers: a
// file fed whole and the same file streamed in bounded windows share the
// line rules (grepStream), so every output mode, with and without context
// lines, with a results cap that cuts mid-file, and across window
// boundaries that split lines, must produce identical output.
func TestGrepStreamMatchesWholeFileFeed(t *testing.T) {
	// Not parallel: stubGrepStreamWindowBytes swaps the package's window.
	stubGrepStreamWindowBytes(t, 7)
	corpus := "needle one\n" +
		"plain\n" +
		"plain\n" +
		"needle two\r\n" +
		"plain\n" +
		"needle three\n" +
		"plain\n" +
		"plain\n" +
		"plain\n" +
		"plain\n" +
		"plain\n" +
		"needle four\n" +
		"plain\n" +
		"tail needle five"
	dir := t.TempDir()
	path := filepath.Join(dir, "corpus.txt")
	writeTestFile(t, path, corpus)
	for _, mode := range []string{"content", "files_with_matches", "count"} {
		for _, contextLines := range []int{0, 1, 2} {
			for _, maxResults := range []int{0, 3} {
				whole, err := newGrepAccum("needle", false, maxResults, mode, contextLines)
				if err != nil {
					t.Fatal(err)
				}
				wholeStop := whole.feed(".", []byte(corpus))
				streamed, err := newGrepAccum("needle", false, maxResults, mode, contextLines)
				if err != nil {
					t.Fatal(err)
				}
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				streamStop, serr := streamed.feedLargeFile(t.Context(), f)
				_ = f.Close()
				if serr != nil {
					t.Fatalf("mode %q context %d cap %d: stream: %v", mode, contextLines, maxResults, serr)
				}
				if streamStop != wholeStop {
					t.Errorf("mode %q context %d cap %d: stream stop = %v, want %v", mode, contextLines, maxResults, streamStop, wholeStop)
				}
				if got, want := streamed.finish(), whole.finish(); got != want {
					t.Errorf("mode %q context %d cap %d: stream output = %q, want the whole-file feed's %q", mode, contextLines, maxResults, got, want)
				}
			}
		}
	}
}

// A named over-cap file whose matching line is itself longer than the read
// cap still cannot be searched — no read may hold one line that long whole —
// but the omission is disclosed, never silent (#4574 round 8, medium 4): the
// result carries the incompleteness note even when nothing else matched, in
// every output mode, while the lines around the skipped one still search.
func TestGrepDisclosesOverlongLinesInANamedOverCapFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	line := "needle" + strings.Repeat("x", 17<<20)
	overlong := filepath.Join(root, "oneline.log")
	writeTestFile(t, overlong, line+"\n")
	mixed := filepath.Join(root, "mixed.log")
	writeTestFile(t, mixed, "needle short\n"+line+"\nneedle tail\n")
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", overlong, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(got)
	if entries != "" {
		t.Fatalf("overlong single line (content) = %q, want no entries: a line over the cap cannot be searched", got)
	}
	if notes == "" {
		t.Error("overlong single line (content) omitted the incompleteness note: an empty match must say why")
	}
	got, err = env.Grep(t.Context(), "needle", overlong, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes = searchresult.Split(got)
	if entries != "" {
		t.Fatalf("overlong single line (count) = %q, want no row: no match was counted", got)
	}
	if notes == "" {
		t.Error("overlong single line (count) omitted the incompleteness note: the undercount must say why")
	}
	got, err = env.Grep(t.Context(), "needle", mixed, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes = searchresult.Split(got)
	if want := "1:needle short\n3:needle tail"; entries != want {
		t.Fatalf("lines around an overlong one (content) = %q, want %q: the skipped line must not stop the rest", got, want)
	}
	if notes == "" {
		t.Error("lines around an overlong one (content) omitted the incompleteness note")
	}
}

// The sandboxed arm's named over-cap file is searched in bounded windows too.
func TestSandboxedGrepSearchesANamedOverCapFile(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes and stubGrepStreamWindowBytes swap
	// the package's cap and window.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	big := filepath.Join(worktree, "big.txt")
	if err := os.WriteFile(big, bytes.Repeat([]byte("needle big\n"), 10), 0o600); err != nil {
		t.Fatal(err)
	}
	stubGrepMaxFileBytes(t, 64)
	stubGrepStreamWindowBytes(t, 8)

	got, err := env.Grep(t.Context(), "needle", big, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	if want := "10"; got != want {
		t.Fatalf("sandboxed named over-cap file (count) = %q, want %q", got, want)
	}
	var wantLines []string
	for i := 1; i <= 10; i++ {
		wantLines = append(wantLines, fmt.Sprintf("%d:needle big", i))
	}
	got, err = env.Grep(t.Context(), "needle", big, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(wantLines, "\n"); got != want {
		t.Fatalf("sandboxed named over-cap file (content) = %q, want %q", got, want)
	}
}

// The streaming scan stays bounded on files a text search should refuse: it
// ends at the first window holding a NUL (a binary tail, the same rule the
// whole-file feed applies to the whole file), and a single line longer than
// the read cap is skipped — its number spent, the scan resuming after it —
// rather than held whole.
func TestGrepStreamSkipsABinaryTailAndOverlongLines(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes and stubGrepStreamWindowBytes swap
	// the package's cap and window.
	root := t.TempDir()
	binaryTail := filepath.Join(root, "binarytail.log")
	writeTestFile(t, binaryTail, "needle head\n"+strings.Repeat("a", 40)+"\nneedle mid\n\x00needle tail\n"+strings.Repeat("b", 20)+"\n")
	overlong := filepath.Join(root, "overlong.log")
	writeTestFile(t, overlong, "needle\n"+strings.Repeat("x", 30)+"needle"+strings.Repeat("x", 40)+"\nneedle end\n")
	stubGrepMaxFileBytes(t, 64)
	stubGrepStreamWindowBytes(t, 16)
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", binaryTail, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	// "needle mid" completes inside the last window before the NUL one, so
	// it stands; nothing at or past the NUL window does. A binary stop is
	// the feed's whole-file binary skip, not a length omission: no note.
	if want := "1:needle head\n3:needle mid"; got != want {
		t.Fatalf("over-cap file with a binary tail = %q, want %q", got, want)
	}
	got, err = env.Grep(t.Context(), "needle", overlong, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(got)
	if want := "1:needle\n3:needle end"; entries != want {
		t.Fatalf("over-cap file with an overlong line = %q, want entries %q", got, want)
	}
	if notes == "" {
		t.Error("over-cap file with an overlong line omitted the incompleteness note")
	}
}

// TestGrepFeedScansWithoutCopyingTheFile pins the native scan's allocation
// floor: a non-matching file's lines are walked as byte views of the buffer
// the reader already produced, so feeding one costs no copy of the file and no
// per-line slice. Results a search emits, and the context lines it holds back,
// are the only places a line's bytes are ever materialized.
//
// Not parallel: testing.AllocsPerRun panics while parallel tests are running.
func TestGrepFeedScansWithoutCopyingTheFile(t *testing.T) {
	if raceDetectorEnabled {
		t.Skip("allocation pins are meaningless under the race detector's instrumentation")
	}
	data := bytes.Repeat([]byte("plain line with nothing to find here\n"), 64)
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if a.feed("corpus.txt", data) {
			t.Fatal("a non-matching file stopped the walk")
		}
	})
	if allocs > 1 {
		t.Fatalf("feeding a %d-byte non-matching file allocated %.0f times, want at most 1 (byte views, no whole-file copy, no per-line slice)", len(data), allocs)
	}
}

// stubPseudoFsRoots points the pseudo-filesystem skip at roots for the
// duration of a test and restores the production list when it ends, so a
// fixture tree can exercise the real walk-time skip without /proc itself.
func stubPseudoFsRoots(t *testing.T, roots ...string) {
	t.Helper()
	orig := pseudoFsRoots
	pseudoFsRoots = roots
	t.Cleanup(func() { pseudoFsRoots = orig })
}

// isPseudoFsPath is the decision both grep arms' walks consult: which paths
// name pseudo-filesystem content. The kernel mount points and anything under
// them are skipped by a walk entering from outside; everything a session
// actually works on — home trees, relative paths, the filesystem root itself,
// and a directory merely named like a mount point — is not.
func TestIsPseudoFsPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path string
		want bool
	}{
		{"/proc", true},
		{"/proc/", true},
		{"/proc/123/root", true},
		{"/proc/self/environ", true},
		{"/sys", true},
		{"/sys/kernel", true},
		{"/dev", true},
		{"/dev/null", true},
		// /dev/shm is carved back out: a tmpfs of ordinary files — the RAM
		// staging area the test gates mint their scratch under — so a
		// search rooted there is ordinary, on the rg arm when rg is present.
		{"/dev/shm", false},
		{"/dev/shm/gate-scratch/001", false},
		{"/", false},
		{"/home/x", false},
		{"/home/x/proc", false},
		{"/procology", false},
		{"/devology", false},
		{"/sysroot", false},
		{"proc/123", false},
		{"./proc", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isPseudoFsPath(tc.path); got != tc.want {
			t.Errorf("isPseudoFsPath(%q) = %t, want %t", tc.path, got, tc.want)
		}
	}
}

// grepReachesPseudoRoot decides which search roots are never handed to
// ripgrep: the filesystem root — every absolute path's ancestor — and any
// other proper ancestor of a pseudo-filesystem root. A root that is itself a
// pseudo root (/proc named directly) does not reach: naming it is a deliberate
// request, like naming a file, and its read is bounded per file instead.
func TestGrepReachesPseudoRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		dir  string
		want bool
	}{
		{"/", true},
		{"/proc", false},
		{"/sys", false},
		{"/dev", false},
		{"/proc/1", false},
		{"/usr", false},
		{"/home/x", false},
		{"relative", false},
	}
	for _, tc := range cases {
		if got := grepReachesPseudoRoot(tc.dir); got != tc.want {
			t.Errorf("grepReachesPseudoRoot(%q) = %t, want %t", tc.dir, got, tc.want)
		}
	}
}

// writeGrepPseudoFsTree lays one match under a real directory, under the
// directory the stubbed pseudo-filesystem roots claim, and under a directory
// merely named like a mount point, plus the needle as a directly named file.
func writeGrepPseudoFsTree(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"real/keep.txt":        "needle\n",
		"pseudo/keep.txt":      "needle\n",
		"pseudo/deep/keep.txt": "needle\n",
		"pseudo/named.txt":     "needle\n",
		"proc/keep.txt":        "needle\n",
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		mkdirAll(t, filepath.Dir(path))
		writeTestFile(t, path, content)
	}
}

// grepPseudoFsWalkResults are the files_with_matches a search of root must
// report: the directory named proc (a basename, not a pseudo root) and the
// real match — never the stubbed pseudo tree's contents.
func grepPseudoFsWalkResults(root string) []string {
	return []string{
		filepath.FromSlash("proc/keep.txt"),
		filepath.FromSlash("real/keep.txt"),
	}
}

// A walk entering pseudo-filesystem content from outside skips it — /proc,
// /sys and /dev hold runtime state, not files to search, and /proc/kcore
// presents as a ~128TB regular file (#4480). A search explicitly rooted
// inside the pseudo tree still searches it, and a file explicitly named as
// the target is still read: the skip bounds what a walk wanders into, never
// what the caller pointed at.
func TestGrepWalkSkipsPseudoFsDirectories(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	writeGrepPseudoFsTree(t, root)
	stubPseudoFsRoots(t, filepath.Join(root, "pseudo"))
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", root, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(got, "\n"); !slices.Equal(lines, grepPseudoFsWalkResults(root)) {
		t.Fatalf("walk from outside = %q, want %q", got, grepPseudoFsWalkResults(root))
	}

	// Explicitly rooted inside the pseudo tree: searched, not skipped.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo"), "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	wantInside := []string{filepath.FromSlash("pseudo/deep/keep.txt"), filepath.FromSlash("pseudo/keep.txt"), filepath.FromSlash("pseudo/named.txt")}
	if lines := strings.Split(got, "\n"); !slices.Equal(lines, wantInside) {
		t.Fatalf("walk rooted inside the pseudo tree = %q, want %q", got, wantInside)
	}

	// A file named as the target is read even though a walk skips its tree.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo", "named.txt"), "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if got != "1:needle" {
		t.Fatalf("named pseudo-tree file = %q, want %q", got, "1:needle")
	}
}

// The sandboxed walk skips pseudo-filesystem directories the same way, and
// reads a named file inside one through its single-file path.
func TestSandboxedGrepWalkSkipsPseudoFsDirectories(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	writeGrepPseudoFsTree(t, worktree)
	stubPseudoFsRoots(t, filepath.Join(worktree, "pseudo"))

	got, err := env.Grep(t.Context(), "needle", worktree, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(got, "\n"); !slices.Equal(lines, grepPseudoFsWalkResults(worktree)) {
		t.Fatalf("sandboxed walk from outside = %q, want %q", got, grepPseudoFsWalkResults(worktree))
	}

	got, err = env.Grep(t.Context(), "needle", filepath.Join(worktree, "pseudo", "named.txt"), "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if got != "1:needle" {
		t.Fatalf("sandboxed named pseudo-tree file = %q, want %q", got, "1:needle")
	}
}

// A search root that reaches a pseudo-filesystem root is never handed to
// ripgrep: rg has no per-file read bound, so /proc/kcore streams into it and
// its match output grows without bound (#4480). The native walk runs instead
// and skips those roots; a root that reaches nothing pseudo still goes to
// rg.
func TestGrepNeverHandsAPseudoFsReachingRootToRipgrep(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	writeGrepPseudoFsTree(t, root)
	stubPseudoFsRoots(t, filepath.Join(root, "pseudo"))
	rec := &grepArgvRecorder{}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = rec
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }

	got, err := env.Grep(t.Context(), "needle", root, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("grep of a pseudo-fs-reaching root handed the search to ripgrep %d time(s)", rec.argvCalls)
	}
	if lines := strings.Split(got, "\n"); !slices.Equal(lines, grepPseudoFsWalkResults(root)) {
		t.Fatalf("native walk after refusing ripgrep = %q, want %q", got, grepPseudoFsWalkResults(root))
	}

	if _, err := env.Grep(t.Context(), "needle", filepath.Join(root, "real"), "", false, 100, "files_with_matches"); err != nil {
		t.Fatal(err)
	}
	// The rg arm also runs rg --files listings for its oversize disclosure
	// (#4574 round 5), so the pin is that ripgrep was used at all, and that
	// the pseudo-rooted search below adds no further call to it.
	afterRgSearch := rec.argvCalls
	if afterRgSearch == 0 {
		t.Fatalf("a root reaching no pseudo root must use ripgrep: argv calls = %d", rec.argvCalls)
	}

	// A file named inside the pseudo tree is still searched — naming it is a
	// deliberate request — but by the native arm: ripgrep cannot bound a
	// named stream that stats small, so nothing inside a pseudo root is handed
	// to it.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo", "named.txt"), "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if rec.argvCalls != afterRgSearch {
		t.Fatalf("a file named inside the pseudo tree must not go to ripgrep: argv calls = %d, want %d (the earlier call only)", rec.argvCalls, afterRgSearch)
	}
	if want := "1:needle"; got != want {
		t.Fatalf("file named inside the pseudo tree = %q, want %q", got, want)
	}
}

// stubGrepMaxFileBytes lowers the per-file read cap for a test and restores
// it when it ends, so a fixture file can exceed the cap without megabytes.
func stubGrepMaxFileBytes(t *testing.T, n int) {
	t.Helper()
	orig := grepMaxFileBytes
	grepMaxFileBytes = n
	t.Cleanup(func() { grepMaxFileBytes = orig })
}

// neverEndingReader is a source whose Read never returns EOF — the shape
// /proc/kcore and /dev/zero both present: a regular file that never runs out.
type neverEndingReader struct{ b byte }

func (r neverEndingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

// countingReader counts how many bytes its wrapped reader actually handed
// over, so a test can prove a capped read stopped rather than drained.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// grepCappedRead ends an effectively-unbounded source at the cap: one byte
// more than grepMaxFileBytes is read, the reader is released, and the file is
// reported over-cap rather than searched partially. A source at or under the
// cap comes back whole and byte-for-byte.
func TestGrepCappedReadEndsAnUnboundedSource(t *testing.T) {
	t.Parallel()
	counting := &countingReader{r: neverEndingReader{b: 'x'}}
	data, err := grepCappedRead(counting)
	if !errors.Is(err, errGrepFileTooLarge) {
		t.Fatalf("unbounded read: err = %v, want errGrepFileTooLarge", err)
	}
	if len(data) != 0 {
		t.Fatalf("over-cap read returned %d bytes, want none", len(data))
	}
	if want := int64(grepMaxFileBytes) + 1; counting.n != want {
		t.Fatalf("read %d bytes from a never-ending source, want exactly %d", counting.n, want)
	}

	// A source exactly at the cap is a file, not an over-cap stream.
	bounded := bytes.Repeat([]byte("needle\n"), grepMaxFileBytes/7+1)[:grepMaxFileBytes]
	counting = &countingReader{r: bytes.NewReader(bounded)}
	data, err = grepCappedRead(counting)
	if err != nil {
		t.Fatalf("at-cap read: %v", err)
	}
	if !bytes.Equal(data, bounded) {
		t.Fatalf("at-cap read returned %d bytes, want the whole %d", len(data), len(bounded))
	}
}

// writeReadCapTree lays out an under-cap small.txt and an over-cap big.txt.
func writeReadCapTree(t *testing.T, root string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "small.txt"), []byte("needle small\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "big.txt"), bytes.Repeat([]byte("needle big\n"), 10), mode); err != nil {
		t.Fatal(err)
	}
}

func newOffReadCapEnv(t *testing.T) (*LocalExecutionEnvironment, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	mkdirAll(t, root)
	writeReadCapTree(t, root, 0o644)
	onlyBig := filepath.Join(base, "onlybig")
	mkdirAll(t, onlyBig)
	if err := os.WriteFile(filepath.Join(onlyBig, "big.txt"), bytes.Repeat([]byte("needle big\n"), 10), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(base, "plain")
	mkdirAll(t, plain)
	writeTestFile(t, filepath.Join(plain, "small.txt"), "needle small\n")
	stubGrepMaxFileBytes(t, 64)
	env := NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	return env, root
}

func newSandboxedReadCapEnv(t *testing.T) (*LocalExecutionEnvironment, string) {
	t.Helper()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	writeReadCapTree(t, worktree, 0o600)
	stubGrepMaxFileBytes(t, 64)
	return env, worktree
}

func checkWalkPastTheReadCap(t *testing.T, env *LocalExecutionEnvironment, root, mode, wantEntries string) {
	t.Helper()
	got, err := env.Grep(t.Context(), "needle", root, "", false, 100, mode)
	if err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(got)
	if entries != wantEntries {
		t.Fatalf("%s walk past the read cap = %q, want only %q", mode, got, wantEntries)
	}
	if notes == "" {
		t.Errorf("%s walk past the read cap omitted the over-cap note", mode)
	}
}

func checkNamedOverCapBigFile(t *testing.T, env *LocalExecutionEnvironment, big string) {
	t.Helper()
	got, err := env.Grep(t.Context(), "needle", big, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	var bigWant []string
	for i := 1; i <= 10; i++ {
		bigWant = append(bigWant, fmt.Sprintf("%d:needle big", i))
	}
	if want := strings.Join(bigWant, "\n"); got != want {
		t.Fatalf("named over-cap file = %q, want %q from the bounded-window search", got, want)
	}
}

// TestGrepOverCapDisclosure pins how a walk past the read cap skips over-cap
// files and discloses them, and how a named over-cap file is searched instead,
// on the off and sandboxed arms.
func TestGrepOverCapDisclosure(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes swaps the package's read cap.
	cases := []struct {
		name  string
		setup func(t *testing.T) (*LocalExecutionEnvironment, string)
		check func(t *testing.T, env *LocalExecutionEnvironment, root string)
	}{
		{
			// The walk skips a file past the read cap the way it skips a binary one —
			// without a match, without spending a result — and says so in a note, on the
			// off arm; a directory holding nothing else says so too, and a tree with no
			// over-cap file says nothing. A file named as the target past the cap is a
			// deliberate request, so it is searched in bounded windows rather than
			// skipped, while a named under-cap file is read whole (#4574 round 4).
			name:  "off arm skips an over-cap walk file and searches named targets",
			setup: newOffReadCapEnv,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				checkWalkPastTheReadCap(t, env, root, "files_with_matches", "small.txt")
				checkWalkPastTheReadCap(t, env, root, "content", "small.txt:1:needle small")
				checkNamedOverCapBigFile(t, env, filepath.Join(root, "big.txt"))
				got, err := env.Grep(t.Context(), "needle", filepath.Join(root, "small.txt"), "", false, 100, "content")
				if err != nil {
					t.Fatal(err)
				}
				if want := "1:needle small"; got != want {
					t.Fatalf("named under-cap file = %q, want %q", got, want)
				}
				base := filepath.Dir(root)
				onlyBig := filepath.Join(base, "onlybig")
				got, err = env.Grep(t.Context(), "needle", onlyBig, "", false, 100, "content")
				if err != nil {
					t.Fatal(err)
				}
				entries, notes := searchresult.Split(got)
				if entries != "" {
					t.Fatalf("walk holding only an over-cap file = %q, want no entries", got)
				}
				if notes == "" {
					t.Error("walk holding only an over-cap file omitted the over-cap note from its empty result")
				}

				// A tree with no over-cap file says nothing: the note appears only when
				// something was actually left out.
				plain := filepath.Join(base, "plain")
				got, err = env.Grep(t.Context(), "needle", plain, "", false, 100, "content")
				if err != nil {
					t.Fatal(err)
				}
				if want := filepath.Join(plain, "small.txt") + ":1:needle small"; got != want {
					t.Fatalf("walk with no over-cap file = %q, want bare %q: the note must not appear unearned", got, want)
				}
			},
		},
		{
			// The sandboxed arm's walk and named-file path apply the same cap, note,
			// and bounded-window search of a named over-cap file, with the walk
			// disclosing its over-cap omissions.
			name:  "sandboxed arm walk and named target past the read cap",
			setup: newSandboxedReadCapEnv,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				checkWalkPastTheReadCap(t, env, root, "files_with_matches", "small.txt")
				checkNamedOverCapBigFile(t, env, filepath.Join(root, "big.txt"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, root := tc.setup(t)
			tc.check(t, env, root)
		})
	}
}

// rgOrderFixture writes a fake rg that emits one content-mode `--null` record
// per path, in the order given — standing in for ripgrep's parallel
// file-completion order.
func rgOrderFixture(t *testing.T, dir string, paths []string) string {
	t.Helper()
	var buf bytes.Buffer
	for _, p := range paths {
		buf.WriteString(p)
		buf.WriteString("\x001:NEEDLE" + strings.Repeat("n", 200) + "\n")
	}
	return rgStreamFixture(t, dir, "rg", buf.Bytes())
}

// Different emission orders may retain different subsets. Every order must
// respect the byte budget and disclose truncation.
func TestGrepOverflowIsBoundedAndDisclosedWhateverTheEmissionOrder(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := t.TempDir()
	const files = 12
	paths := make([]string, 0, files)
	for i := 1; i <= files; i++ {
		path := filepath.Join(root, fmt.Sprintf("f%02d.txt", i))
		writeTestFile(t, path, "NEEDLE\n")
		paths = append(paths, path)
	}
	ascending := append([]string(nil), paths...)
	descending := append([]string(nil), paths...)
	slices.Reverse(descending)

	run := func(rg string) string {
		env := NewLocalExecutionEnvironment(root)
		defer env.Cleanup()
		env.lookPath = func(name string) (string, error) {
			if name != "rg" {
				return "", errors.New("unexpected lookup " + name)
			}
			return rg, nil
		}
		out, err := env.Grep(context.Background(), "NEEDLE", root, "", false, 3, "content")
		if err != nil {
			t.Fatalf("Grep: %v", err)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{"ascending", ascending},
		{"descending", descending},
	} {
		out := run(rgOrderFixture(t, t.TempDir(), tc.order))
		entries, notes := searchresult.Split(out)
		if len(entries) > 2*grepRetainedBytes {
			t.Errorf("%s emission retained %d bytes of entries under a %d-byte budget",
				tc.name, len(entries), grepRetainedBytes)
		}
		if !strings.Contains(notes, "retained-output cap") {
			t.Errorf("%s emission did not disclose the byte truncation: %q", tc.name, out)
		}
	}
}

// An ancestor .gitignore is outside the native walker's search base. Overflow
// must retain ripgrep's exclusions rather than rerun the native walker.
func TestGrepOverflowKeepsRipgrepsExclusions(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 256)

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	writeTestFile(t, filepath.Join(sub, "kept.txt"), "NEEDLE\n")
	writeTestFile(t, filepath.Join(sub, "excluded.txt"), "NEEDLE\n")
	writeRootGitignore(t, root, "excluded.txt\n")
	// The fake rg emits only the kept file's record, flooded past the budget —
	// the shape of a real rg that honored the ancestor .gitignore.
	record := []byte(filepath.Join(sub, "kept.txt") + "\x001:NEEDLE\n")
	rg, _ := floodFixture(t, t.TempDir(), "rg", record, 4096)
	env := rgFakeRgEnv(t, root, rg)

	got, err := env.Grep(context.Background(), "NEEDLE", sub, "", false, 100, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if strings.Contains(got, "excluded.txt") {
		t.Fatalf("an overflow result surfaced a file ripgrep excludes: %q", got)
	}
	if !strings.Contains(got, "retained-output cap") {
		t.Fatalf("an overflow result did not disclose the byte truncation: %q", got)
	}
}

// grepShapeArm is one grep implementation the shape table runs a row through.
type grepShapeArm struct {
	name string
	env  *LocalExecutionEnvironment
}

// grepShapeCase is one search and the lines each arm must produce for it. A
// blank pattern defaults to "foo", and a zero maxResults defaults to 100.
type grepShapeCase struct {
	name, path, mode, pattern string
	glob                      string
	context, maxResults       int
	caseInsensitive           bool
	want                      []string
}

// grepShapeArms builds the fallback arm and, when ripgrep is installed, the
// ripgrep arm over root.
func grepShapeArms(t *testing.T, root string) []grepShapeArm {
	t.Helper()
	fallback := NewLocalExecutionEnvironment(root)
	t.Cleanup(fallback.Cleanup)
	fallback.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	arms := []grepShapeArm{{"fallback", fallback}}
	if rg, err := exec.LookPath("rg"); err == nil {
		withRg := NewLocalExecutionEnvironment(root)
		t.Cleanup(withRg.Cleanup)
		withRg.lookPath = func(string) (string, error) { return rg, nil }
		arms = append(arms, grepShapeArm{"ripgrep", withRg})
	}
	return arms
}

// runGrepShapeCase runs tc through every arm over the arm's root and compares
// each arm's lines with tc.want.
func runGrepShapeCase(t *testing.T, arms []grepShapeArm, tc grepShapeCase) {
	t.Helper()
	pattern := cmp.Or(tc.pattern, "foo")
	maxResults := cmp.Or(tc.maxResults, 100)
	for _, arm := range arms {
		got, err := arm.env.Grep(context.Background(), pattern, tc.path, tc.glob, tc.caseInsensitive, maxResults, tc.mode, tc.context)
		if err != nil {
			t.Fatalf("%s: Grep: %v", arm.name, err)
		}
		if strings.HasSuffix(got, "\n") {
			t.Errorf("%s: output ends with a newline: %q", arm.name, got)
		}
		lines := strings.Split(got, "\n")
		if !slices.Equal(lines, tc.want) {
			t.Errorf("%s: lines = %q, want %q", arm.name, lines, tc.want)
		}
	}
}

// writeGrepShapeTree lays out a small tree both grep implementations search
// the same way: two matching files at different depths, a file with no match,
// and a file whose match sits alone with context around it. The ctx/ files
// match "hit" (never "foo", but for ctx/deep, which pins that a directory's
// files come before a sibling file extending its name) to pin how context windows join: overlapping,
// touching, or apart, and at the end of a file that ends in a newline.
// Each mode-specific fixture gets its own directory so a row's pattern cannot
// match another row's tree.
func writeGrepShapeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"a.go":                      "package a\nfoo one\nbar\n",
		".dotshape":                 "foo hidden\n",
		"sub/b.go":                  "foo two\nfoo three\n",
		"sub/none.txt":              "nothing here\n",
		"ctx.txt":                   "before2\nbefore1\nfoo ctx\nafter1\nafter2\n",
		"ctx/overlap":               "a\nhit 1\nhit 2\nb\n",
		"ctx/touching":              "hit 1\nx\ny\nhit 2\nz\n",
		"ctx/apart":                 "hit 1\nx\ny\nz\nhit 2\n",
		"ctx/eof":                   "before\nhit one\nafter\nhit two\n",
		"ctx/empty":                 "",
		"ctx/deep":                  "foo deep\n",
		"ctx/blank":                 "\n",
		"fallback/hello.txt":        "hello world\ngoodbye world\nhello again\n",
		"case/test.go":              "Hello World\n",
		"case/test.txt":             "hello world\n",
		"hidden/.hidden/secret.txt": "hello hidden\n",
		"hidden/visible.txt":        "hello visible\n",
		"binary/binary.bin":         "hello\x00world\n",
		"binary/text.txt":           "hello world\n",
		"skips/text.txt":            "needle plain\n",
		"skips/blob.bin":            "needle\x00binary\n",
		"skips/.hidden.txt":         "needle hidden file\n",
		"skips/.dir/nested.txt":     "needle hidden dir\n",
		"single/single.txt":         "b1\nb2\nneedle one\na1\nx1\nx2\nb3\nneedle two\na2\n",
		"countsorted/a.txt":         "hit\nhit\n",
		"countsorted/b.txt":         "hit\n",
		"fallbackcase/a.txt":        "HELLO World\n",
		"globfilter/keep.go":        "needle\n",
		"globfilter/skip.txt":       "needle\n",
		"fallbackcontent/a.txt":     "alpha needle\nbeta\n",
		"fallbackfiles/a.txt":       "needle here\n",
		"fallbackfiles/b.txt":       "no match\n",
		"fallbackseam/a.txt":        "hello needle world\nother line\n",
		"pkg/b.txt":                 "find_me here\n",
		"styles/styles.css":         "width: var(--font-size-body);\n",
		"ctxlines/a.txt":            "before2\nbefore1\nMATCH line\nafter1\nafter2\n",
		"modes/a.txt":               "hello world",
		"modes/b.txt":               "hello again",
		"modes/c.txt":               "no match",
		"countsingle/a.txt":         "hello\nhello",
		"countmulti/a.txt":          "hello\nhello\ngoodbye",
		"countmulti/b.txt":          "hello once",
		"contentdefault/a.txt":      "hello world\n",
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		mkdirAll(t, filepath.Dir(path))
		writeTestFile(t, path, content)
	}
	return root
}

// TestGrepEmitsOneShapeWithOrWithoutRipgrep runs the ripgrep arm and the
// native fallback against the same tree and asks for the same text: paths
// relative to the workspace root when searching under it (#6176 supersedes #3259), and no trailing newline; context
// windows that overlap or touch joined into one group, and a "--" only between
// groups apart; and files in the same order. Without ripgrep installed only
// the fallback is checked.
func TestGrepEmitsOneShapeWithOrWithoutRipgrep(t *testing.T) {
	root := writeGrepShapeTree(t)
	arms := grepShapeArms(t, root)

	cases := []grepShapeCase{
		{name: "content from the root", mode: "content", want: []string{
			filepath.FromSlash("a.go") + ":2:foo one",
			filepath.FromSlash("ctx/deep") + ":1:foo deep",
			filepath.FromSlash("ctx.txt") + ":3:foo ctx",
			filepath.FromSlash("sub/b.go") + ":1:foo two",
			filepath.FromSlash("sub/b.go") + ":2:foo three",
		}},
		{name: "content from a subdirectory", path: "sub", mode: "content", want: []string{
			filepath.FromSlash("sub/b.go") + ":1:foo two",
			filepath.FromSlash("sub/b.go") + ":2:foo three",
		}},
		{name: "files with matches", mode: "files_with_matches", want: []string{
			"a.go", filepath.FromSlash("ctx/deep"), "ctx.txt", filepath.FromSlash("sub/b.go"),
		}},
		{name: "count", mode: "count", want: []string{
			"a.go:1", filepath.FromSlash("ctx/deep") + ":1", "ctx.txt:1", filepath.FromSlash("sub/b.go") + ":2",
		}},
		{name: "content with context in one file", path: "ctx.txt", mode: "content", context: 1, want: []string{
			"2-before1", "3:foo ctx", "4-after1",
		}},
		{name: "one named file", path: "sub/b.go", mode: "content", want: []string{
			"1:foo two", "2:foo three",
		}},
		{name: "one named file's matches", path: "a.go", mode: "files_with_matches", want: []string{"a.go"}},
		{name: "one named file's count", path: "sub/b.go", mode: "count", want: []string{"2"}},
		{name: "overlapping context windows join", path: "ctx/overlap", pattern: "hit", context: 1, want: []string{
			"1-a", "2:hit 1", "3:hit 2", "4-b",
		}},
		{name: "touching context windows join", path: "ctx/touching", pattern: "hit", context: 1, want: []string{
			"1:hit 1", "2-x", "3-y", "4:hit 2", "5-z",
		}},
		{name: "context windows apart get a separator", path: "ctx/apart", pattern: "hit", context: 1, want: []string{
			"1:hit 1", "2-x", "--", "4-z", "5:hit 2",
		}},
		{name: "context stops at the last line", path: "ctx/eof", pattern: "hit", context: 1, want: []string{
			"1-before", "2:hit one", "3-after", "4:hit two",
		}},
		{name: "no empty line past the last one", path: "ctx/eof", pattern: "^$", want: []string{""}},
		{name: "an empty file has no lines", path: "ctx/empty", pattern: "^", context: 1, want: []string{""}},
		{name: "a lone newline is one empty line", path: "ctx/blank", pattern: "^", context: 1, want: []string{"1:"}},
		// #6201's adopted -g override: a glob naming a dotfile surfaces it in
		// both arms — the same file, the same row — while the default cases
		// above keep excluding it.
		{name: "a glob filter surfaces a dotfile it names", glob: ".dotshape", mode: "content", want: []string{
			".dotshape:1:foo hidden",
		}},
		{name: "an empty output mode defaults to content", path: "contentdefault", pattern: "hello", want: []string{
			"contentdefault/a.txt:1:hello world",
		}},
		{name: "fallback content mode reports the matching line", path: "fallbackcontent", pattern: "needle", want: []string{
			"fallbackcontent/a.txt:1:alpha needle",
		}},
		{name: "fallback without ripgrep finds matching lines", path: "fallback", pattern: "hello", want: []string{
			"fallback/hello.txt:1:hello world",
			"fallback/hello.txt:3:hello again",
		}},
		{name: "a relative path resolves under the root", path: "pkg", pattern: "find_me", want: []string{
			"pkg/b.txt:1:find_me here",
		}},
		{name: "fallback reports a matching line", path: "fallbackseam", pattern: "needle", want: []string{
			"fallbackseam/a.txt:1:hello needle world",
		}},
		{name: "case-insensitive matching covers both cases", path: "case", pattern: "HELLO", caseInsensitive: true, want: []string{
			"case/test.go:1:Hello World",
			"case/test.txt:1:hello world",
		}},
		{name: "case-insensitive fallback matches uppercase", path: "fallbackcase", pattern: "hello", caseInsensitive: true, want: []string{
			"fallbackcase/a.txt:1:HELLO World",
		}},
		{name: "a glob filter excludes a file with another extension", path: "case", pattern: "hello", glob: "*.go", want: []string{""}},
		{name: "a glob filter keeps only the matching extension", path: "globfilter", pattern: "needle", glob: "*.go", mode: "content", want: []string{
			"globfilter/keep.go:1:needle",
		}},
		{name: "brace alternatives expand into file patterns", path: "case", pattern: "hello", glob: "*.{go,txt}", caseInsensitive: true, want: []string{
			"case/test.go:1:Hello World",
			"case/test.txt:1:hello world",
		}},
		{name: "hidden directories are skipped", path: "hidden", pattern: "hello", want: []string{
			"hidden/visible.txt:1:hello visible",
		}},
		{name: "binary files are skipped", path: "binary", pattern: "hello", want: []string{
			"binary/text.txt:1:hello world",
		}},
		{name: "hidden files, hidden directories and binary files are skipped", path: "skips", pattern: "needle", want: []string{
			"skips/text.txt:1:needle plain",
		}},
		{name: "a named file omits the filename from content lines", path: "single/single.txt", pattern: "needle", want: []string{
			"3:needle one",
			"8:needle two",
		}},
		{name: "a named file omits the filename from context lines", path: "single/single.txt", pattern: "needle", mode: "content", context: 1, want: []string{
			"2-b2",
			"3:needle one",
			"4-a1",
			"--",
			"7-b3",
			"8:needle two",
			"9-a2",
		}},
		{name: "a named file's count omits the filename", path: "single/single.txt", pattern: "needle", mode: "count", want: []string{"2"}},
		{name: "a dash-prefixed pattern matches literally", path: "styles", pattern: "--font-size-body", mode: "content", want: []string{
			"styles/styles.css:1:width: var(--font-size-body);",
		}},
		{name: "context lines surround a match in a small file", path: "ctxlines", pattern: "MATCH", context: 1, want: []string{
			"ctxlines/a.txt-2-before1",
			"ctxlines/a.txt:3:MATCH line",
			"ctxlines/a.txt-4-after1",
		}},
		{name: "files with matches lists only matching files", path: "modes", pattern: "hello", mode: "files_with_matches", want: []string{
			"modes/a.txt",
			"modes/b.txt",
		}},
		{name: "files with matches omits line content", path: "fallbackfiles", pattern: "needle", mode: "files_with_matches", want: []string{
			"fallbackfiles/a.txt",
		}},
		{name: "count reports sorted per-file counts", path: "countsorted", pattern: "hit", mode: "count", want: []string{
			"countsorted/a.txt:2",
			"countsorted/b.txt:1",
		}},
		{name: "count reports one matching file", path: "countsingle", pattern: "hello", mode: "count", want: []string{
			"countsingle/a.txt:2",
		}},
		{name: "count reports each matching file with its count", path: "countmulti", pattern: "hello", mode: "count", want: []string{
			"countmulti/a.txt:2",
			"countmulti/b.txt:1",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runGrepShapeCase(t, arms, tc)
		})
	}
}

// TestGrepSubdirectoryPathsRoundTripIntoReadFile tests that paths returned from
// subdirectory and single-file searches resolve against the environment root
// and round-trip into ReadFile without hitting same-named root decoys (#6176).
func TestGrepSubdirectoryPathsRoundTripIntoReadFile(t *testing.T) {
	root := t.TempDir()
	rootDecoy := filepath.Join(root, "b.go")
	writeTestFile(t, rootDecoy, "package main\n// decoy root b.go: target pattern\n")
	subDir := filepath.Join(root, "sub")
	mkdirAll(t, subDir)
	subTarget := filepath.Join(subDir, "b.go")
	writeTestFile(t, subTarget, "package sub\n// sub/b.go target pattern\n// second line target pattern\n")

	fallback := NewLocalExecutionEnvironment(root)
	defer fallback.Cleanup()
	fallback.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	type grepArm struct {
		name string
		env  *LocalExecutionEnvironment
	}
	arms := []grepArm{{"fallback", fallback}}
	if rg, err := exec.LookPath("rg"); err == nil {
		withRg := NewLocalExecutionEnvironment(root)
		defer withRg.Cleanup()
		withRg.lookPath = func(string) (string, error) { return rg, nil }
		arms = append(arms, grepArm{"ripgrep", withRg})
	}

	expectedSubB := filepath.FromSlash("sub/b.go")

	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			// 1. Directory search with path="sub", output_mode="content"
			contentOut, err := arm.env.Grep(context.Background(), "target pattern", "sub", "", false, 100, "content")
			if err != nil {
				t.Fatalf("%s: Grep content: %v", arm.name, err)
			}
			wantContent := expectedSubB + ":2:// sub/b.go target pattern\n" + expectedSubB + ":3:// second line target pattern"
			if contentOut != wantContent {
				t.Fatalf("%s: content = %q, want %q", arm.name, contentOut, wantContent)
			}
			readContent, err := arm.env.ReadFile(expectedSubB, nil, nil)
			if err != nil || !strings.Contains(readContent, "sub/b.go target pattern") || strings.Contains(readContent, "decoy") {
				t.Fatalf("%s: ReadFile round-trip failed: content=%q, err=%v", arm.name, readContent, err)
			}

			// 2. Directory search with path="sub", output_mode="files_with_matches"
			filesOut, err := arm.env.Grep(context.Background(), "target pattern", "sub", "", false, 100, "files_with_matches")
			if err != nil {
				t.Fatalf("%s: Grep files_with_matches: %v", arm.name, err)
			}
			if filesOut != expectedSubB {
				t.Fatalf("%s: files_with_matches = %q, want %q", arm.name, filesOut, expectedSubB)
			}
			readFiles, err := arm.env.ReadFile(filesOut, nil, nil)
			if err != nil || !strings.Contains(readFiles, "sub/b.go target pattern") || strings.Contains(readFiles, "decoy") {
				t.Fatalf("%s: ReadFile round-trip for files_with_matches failed: content=%q, err=%v", arm.name, readFiles, err)
			}

			// 3. Directory search with path="sub", output_mode="count"
			countOut, err := arm.env.Grep(context.Background(), "target pattern", "sub", "", false, 100, "count")
			if err != nil {
				t.Fatalf("%s: Grep count: %v", arm.name, err)
			}
			wantCount := expectedSubB + ":2"
			if countOut != wantCount {
				t.Fatalf("%s: count = %q, want %q", arm.name, countOut, wantCount)
			}

			// 4. Single-file search path="sub/b.go" in all 3 modes
			// 4a. content: prefix-free line numbers
			sfContent, err := arm.env.Grep(context.Background(), "target pattern", "sub/b.go", "", false, 100, "content")
			if err != nil || sfContent != "2:// sub/b.go target pattern\n3:// second line target pattern" {
				t.Fatalf("%s: single-file content = %q, want prefix-free line numbers, err=%v", arm.name, sfContent, err)
			}
			// 4b. count: bare count
			sfCount, err := arm.env.Grep(context.Background(), "target pattern", "sub/b.go", "", false, 100, "count")
			if err != nil || sfCount != "2" {
				t.Fatalf("%s: single-file count = %q, want \"2\", err=%v", arm.name, sfCount, err)
			}
			// 4c. files_with_matches: returns workspace-relative path
			sfFiles, err := arm.env.Grep(context.Background(), "target pattern", "sub/b.go", "", false, 100, "files_with_matches")
			if err != nil || sfFiles != expectedSubB {
				t.Fatalf("%s: single-file files_with_matches = %q, want %q, err=%v", arm.name, sfFiles, expectedSubB, err)
			}
		})
	}
}

// TestRipgrepOutputLinesTakesTheFallbacksShape pins the reshaping on recorded
// rg output, so hosts without ripgrep cover it too.
func TestRipgrepOutputLinesTakesTheFallbacksShape(t *testing.T) {
	dir := filepath.Join(string(filepath.Separator)+"work", "repo")
	sep := string(filepath.Separator)
	cases := []struct {
		name      string
		stdout    string
		target    string
		oneFile   bool
		filesOnly bool
		want      []string
	}{
		{
			name:   "content under a directory, with a context group",
			stdout: dir + sep + "a.go\x002:foo\n--\n" + dir + sep + "sub" + sep + "b.go\x001-before\n" + dir + sep + "sub" + sep + "b.go\x002:foo\n",
			want:   []string{"a.go:2:foo", "--", "sub" + sep + "b.go-1-before", "sub" + sep + "b.go:2:foo"},
		},
		{name: "files with matches", stdout: dir + sep + "a.go\x00" + dir + sep + "b.go\x00", filesOnly: true, want: []string{"a.go", "b.go"}},
		// rg searches files in parallel and prints them in the order they
		// finish; the lines come back in path order, so the cap keeps the
		// same lines on every run (#3284).
		// The native walk lists a directory's files before a sibling file
		// whose name extends the directory's ("ctx/" before "ctx.txt"), so
		// paths compare one segment at a time.
		{name: "a directory before a sibling file sharing its prefix", stdout: dir + sep + "ctx.txt\x00" + dir + sep + "ctx" + sep + "m.txt\x00", filesOnly: true, want: []string{"ctx" + sep + "m.txt", "ctx.txt"}},
		{name: "files in the order rg finished them", stdout: dir + sep + "b.go\x00" + dir + sep + "a.go\x00", filesOnly: true, want: []string{"a.go", "b.go"}},
		{
			name:   "context groups in the order rg finished their files",
			stdout: dir + sep + "b.go\x001:foo\n" + dir + sep + "b.go\x002-x\n--\n" + dir + sep + "b.go\x009:foo\n--\n" + dir + sep + "a.go\x003:foo\n",
			want:   []string{"a.go:3:foo", "--", "b.go:1:foo", "b.go-2-x", "--", "b.go:9:foo"},
		},
		{name: "count", stdout: dir + sep + "a.go\x0012\n", want: []string{"a.go:12"}},
		{
			name:   "a name holding a newline",
			stdout: dir + sep + "a\nb.md\x001-x\n" + dir + sep + "a\nb.md\x002:foo\n--\n" + dir + sep + "c.md\x009:foo\n",
			want:   []string{`"a\nb.md"-1-x`, `"a\nb.md":2:foo`, "--", "c.md:9:foo"},
		},
		{name: "a name holding a newline, files with matches", stdout: dir + sep + "a\nb.md\x00", filesOnly: true, want: []string{`"a\nb.md"`}},
		{name: "a named file's matches", stdout: filepath.Join(dir, "a.go") + "\x00", target: filepath.Join(dir, "a.go"), oneFile: true, filesOnly: true, want: []string{"a.go"}},
		{name: "a named file's lines", stdout: "1:foo\n2:foo\n", oneFile: true, want: []string{"1:foo", "2:foo"}},
		{name: "a named file's count", stdout: "2\n", oneFile: true, want: []string{"2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := cmp.Or(tc.target, dir)
			mode := "content"
			if tc.filesOnly {
				mode = "files_with_matches"
			}
			entries := ripgrepOutputEntries(tc.stdout, target, dir, tc.oneFile, mode)
			var got []string
			for _, e := range entries {
				got = append(got, e.line)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ripgrepOutputEntries lines = %q, want %q", got, tc.want)
			}
		})
	}
}

// writeGrepTruncationTree lays out three files with one match each, a fourth
// file holding three matching lines for a search of one named file, context
// windows apart, and files for the result and count caps.
func writeGrepTruncationTree(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"tree/a.txt":         "needle a\n",
		"tree/b.txt":         "needle b\n",
		"tree/c.txt":         "needle c\n",
		"three.txt":          "needle 1\nneedle 2\nneedle 3\n",
		"ctx/apart":          "hit 1\nx\ny\nz\nhit 2\n",
		"cap/many.txt":       strings.Repeat("match line\n", 20),
		"capneedle/many.txt": strings.Repeat("needle\n", 20),
		"capcount/a.txt":     "hit\n",
		"capcount/b.txt":     "hit\n",
		"capcount/c.txt":     "hit\n",
		"capcount/d.txt":     "hit\n",
		"capcount/e.txt":     "hit\n",
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		mkdirAll(t, filepath.Dir(path))
		writeTestFile(t, path, content)
	}
}

// checkGrepTruncation asks each output mode for three results under a cap of
// two and under a cap of three. A search the cap cut shows the first two
// results and then, after a blank line, a note saying it was cut and how to
// see the rest (#4186: a note never reads as a result); a search
// that found exactly as many results as the cap allows says nothing, so a
// model can tell a complete result from a partial one (#4169).
func checkGrepTruncation(t *testing.T, arm string, env *LocalExecutionEnvironment, root string) {
	t.Helper()
	const note = "[results truncated at 2; narrow the path or glob_filter, or raise max_results]"
	// One named file has one files_with_matches or count row, so only its
	// content can hold three results.
	for _, tc := range []struct{ path, mode string }{
		{"tree", "content"}, {"tree", "files_with_matches"}, {"tree", "count"}, {"three.txt", "content"},
	} {
		path, mode := tc.path, tc.mode
		cut, err := env.Grep(t.Context(), "needle", filepath.Join(root, path), "", false, 2, mode)
		if err != nil {
			t.Fatalf("%s: grep %s %s (cap 2): %v", arm, path, mode, err)
		}
		lines := strings.Split(cut, "\n")
		if len(lines) != 4 || lines[2] != "" || lines[3] != note {
			t.Errorf("%s: grep %s %s with three results and a cap of 2 = %q, want two results, a blank line, then %q", arm, path, mode, cut, note)
		}
		whole, err := env.Grep(t.Context(), "needle", filepath.Join(root, path), "", false, 3, mode)
		if err != nil {
			t.Fatalf("%s: grep %s %s (cap 3): %v", arm, path, mode, err)
		}
		if len(strings.Split(whole, "\n")) != 3 || strings.Contains(whole, "truncated") {
			t.Errorf("%s: grep %s %s with three results and a cap of 3 = %q, want the three results and no note", arm, path, mode, whole)
		}
	}
}

// TestGrepCapDisclosure pins the note a cut search shows and how the results
// cap counts output rows: context lines and separators included, exact-cap
// output without a note, and count rows capped with the same note, across the
// fallback, ripgrep and sandboxed arms.
func TestGrepCapDisclosure(t *testing.T) {
	type grepCapCase struct {
		name string
		run  func(t *testing.T)
	}
	root := t.TempDir()
	writeGrepTruncationTree(t, root)
	arms := grepShapeArms(t, root)
	cases := []grepCapCase{
		{
			name: "fallback and ripgrep disclose a cap cut",
			run: func(t *testing.T) {
				checkGrepTruncation(t, "fallback", arms[0].env, root)
				if len(arms) < 2 {
					t.Skip("ripgrep not installed; cannot check the rg arm")
				}
				checkGrepTruncation(t, "ripgrep", arms[1].env, root)
			},
		},
		{
			name: "sandboxed arm discloses a cap cut",
			run: func(t *testing.T) {
				env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
				writeGrepTruncationTree(t, worktree)
				checkGrepTruncation(t, "sandboxed", env, worktree)
			},
		},
	}
	for _, sc := range []grepShapeCase{
		{name: "the cap counts context lines and separators", path: "ctx/apart", pattern: "hit", context: 1, maxResults: 4, want: []string{
			"1:hit 1", "2-x", "--", "4-z", "", grepTruncationNote(4),
		}},
		{name: "output exactly at the cap has no note", path: "ctx/apart", pattern: "hit", context: 1, maxResults: 5, want: []string{
			"1:hit 1", "2-x", "--", "4-z", "5:hit 2",
		}},
		{name: "the result cap keeps the first five matching lines", path: "cap", pattern: "match", maxResults: 5, want: []string{
			"cap/many.txt:1:match line",
			"cap/many.txt:2:match line",
			"cap/many.txt:3:match line",
			"cap/many.txt:4:match line",
			"cap/many.txt:5:match line",
			"",
			grepTruncationNote(5),
		}},
		{name: "the fallback result cap keeps three matching lines", path: "capneedle", pattern: "needle", maxResults: 3, want: []string{
			"capneedle/many.txt:1:needle",
			"capneedle/many.txt:2:needle",
			"capneedle/many.txt:3:needle",
			"",
			grepTruncationNote(3),
		}},
		{name: "count mode reports every matching file under the cap", path: "capcount", pattern: "hit", mode: "count", want: []string{
			"capcount/a.txt:1",
			"capcount/b.txt:1",
			"capcount/c.txt:1",
			"capcount/d.txt:1",
			"capcount/e.txt:1",
		}},
		{name: "count mode caps matching rows with the truncation note", path: "capcount", pattern: "hit", mode: "count", maxResults: 3, want: []string{
			"capcount/a.txt:1",
			"capcount/b.txt:1",
			"capcount/c.txt:1",
			"",
			grepTruncationNote(3),
		}},
	} {
		cases = append(cases, grepCapCase{
			name: sc.name,
			run:  func(t *testing.T) { runGrepShapeCase(t, arms, sc) },
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

// stubGrepRetainedBytes shrinks the retained-output byte budget and restores
// it when the test ends, so fixture-sized result lines can cross it without
// megabytes.
func stubGrepRetainedBytes(t *testing.T, n int) {
	t.Helper()
	testswap.Swap(t, &grepRetainedBytes, n)
}

// A search's retained output is bounded by bytes, not only by maxResults:
// every emitted line can be as long as the read cap, so a hundred matching
// lines of that shape would retain gigabytes before the join doubles them
// (#4574 round 10, HIGH). The byte budget cuts the way the results cap does
// — the line that crosses it is left out with everything after it, and a
// note says so — while an ordinary search, whose output sits far below the
// budget, comes back unchanged.
func TestGrepBoundsItsRetainedOutputByBytes(t *testing.T) {
	// Not parallel: stubGrepRetainedBytes swaps the package's byte budget.
	stubGrepRetainedBytes(t, 240)
	// 58-byte fixture lines, 60-byte emitted lines once the "N:" prefix
	// counts: the budget measures what is retained, the formatted line.
	lines := make([]string, 5)
	for i := range lines {
		lines[i] = "needle" + strings.Repeat("a", 52) // 58 bytes
	}
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	a.feed(".", []byte(strings.Join(lines, "\n")+"\n"))
	entries, notes := searchresult.Split(a.finish())
	want := make([]string, 4)
	for i, l := range lines[:4] {
		want[i] = fmt.Sprintf("%d:%s", i+1, l)
	}
	if entries != strings.Join(want, "\n") {
		t.Errorf("five 60-byte matches under a 240-byte budget = %q, want the first four lines %q: the fifth crosses the budget and must be left out", entries, strings.Join(want, "\n"))
	}
	if notes == "" {
		t.Error("byte-budget cut omitted its note: a model must not read the first lines as all the matches")
	}

	// One line longer than the whole budget leaves nothing retained, and
	// the note says why the result is empty.
	huge := "needle" + strings.Repeat("b", 300)
	a2, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	a2.feed(".", []byte(huge+"\n"))
	entries, notes = searchresult.Split(a2.finish())
	if entries != "" {
		t.Errorf("a 306-byte match under a 240-byte budget = %q, want no entries: a line that alone crosses the budget cannot be retained", entries)
	}
	if notes == "" {
		t.Error("a single over-budget match omitted its note: the empty result must say why")
	}
}

// The same bound holds with the real constants: a named 10 MiB file of ten
// matching 1 MiB lines retains at most the byte budget's worth, cut at the
// line that crosses it, while count mode — one small row — still reports
// every match.
func TestGrepRetainsAtMostTheByteBudgetFromALargeNamedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	big := filepath.Join(root, "big.log")
	line := "needle" + strings.Repeat("x", 1<<20-len("needle"))
	if err := os.WriteFile(big, bytes.Repeat([]byte(line+"\n"), 10), 0o644); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", big, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(got)
	gotLines := strings.Split(entries, "\n")
	// 8 MiB admits seven whole 1 MiB lines once each "N:" prefix counts;
	// the eighth crosses it.
	if len(gotLines) != 7 || len(entries) > grepRetainedBytes+10 {
		t.Errorf("ten 1 MiB matches under the byte budget = %d lines, %d bytes, want seven lines within %d bytes", len(gotLines), len(entries), grepRetainedBytes)
	}
	if notes == "" {
		t.Error("byte-budget cut omitted its note")
	}
	got, err = env.Grep(t.Context(), "needle", big, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes = searchresult.Split(got)
	if entries != "10" || notes != "" {
		t.Errorf("count mode under the byte budget = %q (notes %q), want the one row 10 and no note: counting retains no lines", entries, notes)
	}
}

// The streaming search's before-context ring is retention too: a context
// line longer than its share of the retained budget keeps its tail — the
// part adjacent to the match the context orients — with the cut disclosed
// in the line itself.
func TestGrepStreamTruncatesOversizedContextToItsByteShare(t *testing.T) {
	// Not parallel: stubGrepRetainedBytes swaps the package's byte budget.
	stubGrepRetainedBytes(t, 300)
	ctx1 := "filler" + strings.Repeat("a", 139) + "END1" // 150 bytes
	ctx2 := "filler" + strings.Repeat("b", 139) + "END2" // 150 bytes
	a, err := newGrepAccum("needle", false, 100, "content", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.feedLargeFile(t.Context(), strings.NewReader(ctx1+"\n"+ctx2+"\nneedle\n")); err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(a.finish())
	gotLines := strings.Split(entries, "\n")
	if len(gotLines) != 3 || gotLines[2] != "3:needle" {
		t.Fatalf("two truncated context lines and a match = %q, want three lines ending in the match", entries)
	}
	for i, want := range []string{"END1", "END2"} {
		if !strings.HasSuffix(gotLines[i], want) {
			t.Errorf("context line %d = %q, want its tail kept: the tail is the end adjacent to the match", i+1, gotLines[i])
		}
		if len(gotLines[i]) > 102 { // "1-" prefix + the 100-byte share
			t.Errorf("context line %d is %d bytes, want at most its 100-byte share plus the line-number prefix", i+1, len(gotLines[i]))
		}
	}
	if notes != "" {
		t.Errorf("context truncation raised a result note %q, want none: the whole output fits the budget", notes)
	}
}

// ctxOmissionPattern captures the count a context-truncation marker reports.
var ctxOmissionPattern = regexp.MustCompile(`^\[\.\.\. (\d+) bytes omitted \.\.\.\]`)

// TestTruncateContextLineReportsTheBytesItRemoves pins the omission count to
// the bytes the marker actually replaced. The marker's own length depends on
// the digit width of the count it reports, so a count computed from a
// one-digit placeholder while the tail is sliced with the final marker's
// length removes one more byte than it admits: a 150-byte line trimmed to 100
// reported 75 omitted but dropped 76.
func TestTruncateContextLineReportsTheBytesItRemoves(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ n, keep int }{
		{150, 100},
		{128, 64},
		{1000, 100},
		{1500, 200},
		{20000, 32},
		{1000, 20}, // no room for any tail: the marker alone, disclosing all of it
	} {
		text := strings.Repeat("x", tc.n)
		out := truncateContextLine([]byte(text), tc.keep)
		m := ctxOmissionPattern.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d) = %q, want an omission marker", tc.n, tc.keep, out)
		}
		reported, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d): unparsable count %q", tc.n, tc.keep, m[1])
		}
		removed := tc.n - (len(out) - len(m[0]))
		if reported != removed {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d) reports %d bytes omitted but removes %d (%q)", tc.n, tc.keep, reported, removed, out)
		}
	}
}

// TestGrepWholeFileFeedEmitsBeforeContextWhole pins the in-memory scan's
// before-context against the streaming bound: a file read whole holds its
// lines as views of the caller's buffer, so a long context line is emitted in
// full, bounded only by the retained-output budget the emitted row already
// answers to. The per-line clipping is the streaming windows' own necessity —
// their buffer scrolls, so the context ring there must own, and bound, what
// it holds.
func TestGrepWholeFileFeedEmitsBeforeContextWhole(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 1<<20) // past the per-line share context_lines=10 allots, well under the retained cap
	a, err := newGrepAccum("needle", false, 100, "content", 10)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	if a.feed("log.jsonl", []byte(long+"\nneedle\n")) {
		t.Fatal("a two-line file stopped the walk")
	}
	out := a.finish()
	if !strings.Contains(out, "-1-"+long) {
		t.Fatalf("the whole-file scan clipped its before-context line: %d-byte output", len(out))
	}
	if strings.Contains(out, "bytes omitted") {
		t.Fatalf("the whole-file scan disclosed a context clip that never happened: %q", out[:min(len(out), 120)])
	}

	// The streaming windows are the other policy, and must stay so: their
	// views die with the window that holds them, so the context ring owns a
	// copy clipped to its share — the clip the marker discloses.
	path := filepath.Join(t.TempDir(), "corpus.txt")
	writeTestFile(t, path, long+"\nneedle\n")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	streamed, err := newGrepAccum("needle", false, 100, "content", 10)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	if _, err := streamed.feedLargeFile(t.Context(), f); err != nil {
		t.Fatalf("feedLargeFile: %v", err)
	}
	streamedOut := streamed.finish()
	if !strings.Contains(streamedOut, "needle") {
		t.Fatalf("the streaming scan lost the match: %q", streamedOut[:min(len(streamedOut), 120)])
	}
	if !strings.Contains(streamedOut, "bytes omitted") {
		t.Fatalf("the streaming scan stopped clipping its held before-context: %d-byte output", len(streamedOut))
	}
}

// floodFixture writes an executable that emits record bytes from a file whose
// size exceeds the 8 MiB capture cap, standing in for a ripgrep search whose
// stdout is a real record stream too large to hold.
func floodFixture(t *testing.T, dir, name string, record []byte, minBytes int) (
	string, string,
) {
	t.Helper()
	rec := filepath.Join(dir, name+".records")
	var buf bytes.Buffer
	for buf.Len() < minBytes {
		buf.Write(record)
	}
	if err := os.WriteFile(rec, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec cat " + shellQuotePath(rec) + "\n"
	exe := filepath.Join(dir, name)
	writeExecFixture(t, exe, script)
	return exe, rec
}

// shellQuotePath single-quotes a fixture path for the sh fixture scripts; the
// paths the tests mint carry no quotes, so the simple wrap is exact.
func shellQuotePath(p string) string { return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'" }

// TestGrepArmsDiscloseByteTruncationTheSameWay runs the same fixture through
// both grep arms and requires the same byte-truncation DISCLOSURE: the same note
// after the blank-line separator. The result SETS differ by design — on an
// overflow the rg arm parses ripgrep's own retained records so it keeps
// ripgrep's exclusion rules, while the native arm walks with its own (#4621 M2)
// — so equality of entries is deliberately not required. Before the round-1 fix
// the rg arm emitted no note at all while the native arm did.
func TestGrepArmsDiscloseByteTruncationTheSameWay(t *testing.T) {
	// Not parallel: shrinks the package-wide grepRetainedBytes budget.
	root := t.TempDir()
	const files = 6
	// Each matching line is long, so a handful of retained lines already cross
	// the shrunken byte budget.
	line := strings.Repeat("n", 200) + "NEEDLE"
	for i := 1; i <= files; i++ {
		writeTestFile(t, filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), line+"\n")
	}
	origRetained := grepRetainedBytes
	grepRetainedBytes = 512
	t.Cleanup(func() { grepRetainedBytes = origRetained })

	// Native arm: ripgrep unavailable, so the walk itself applies the budget.
	nativeEnv := NewLocalExecutionEnvironment(root)
	defer nativeEnv.Cleanup()
	nativeEnv.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	nativeOut, err := nativeEnv.Grep(context.Background(), "NEEDLE", root, "", false, 1_000_000, "content")
	if err != nil {
		t.Fatalf("native arm: %v", err)
	}
	if !strings.Contains(nativeOut, "retained-output cap") {
		t.Fatalf("native arm did not disclose the byte truncation: %q", nativeOut)
	}

	// rg arm: a fake rg whose stdout is a valid record stream well past the cap.
	record := []byte(filepath.Join(root, "flood", "f.txt") + "\x001:NEEDLE\n")
	rg, _ := floodFixture(t, t.TempDir(), "rg", record, 9<<20)
	rgEnv := NewLocalExecutionEnvironment(root)
	defer rgEnv.Cleanup()
	rgEnv.lookPath = func(name string) (string, error) {
		if name != "rg" {
			return "", fmt.Errorf("unexpected lookup %q", name)
		}
		return rg, nil
	}
	rgOut, err := rgEnv.Grep(context.Background(), "NEEDLE", root, "", false, 1_000_000, "content")
	if err != nil {
		t.Fatalf("rg arm: %v", err)
	}
	_, nativeNotes := searchresult.Split(nativeOut)
	_, rgNotes := searchresult.Split(rgOut)
	if nativeNotes == "" {
		t.Fatalf("native arm carried no disclosure note: %q", nativeOut)
	}
	// The rg arm's note block opens with the same byte-truncation note and then
	// shows the stream's last records (rgCapture's tail), which the native arm's
	// line-by-line retention has no counterpart for.
	if !strings.HasPrefix(rgNotes, nativeNotes) {
		t.Fatalf("grep arms disclosed byte truncation differently:\n rg notes     = %q\n native notes = %q", rgNotes, nativeNotes)
	}
}

func TestGrepAccum_ClonesRowTextAwayFromFileBuffer(t *testing.T) {
	t.Parallel()

	// A retained row whose string data still lies inside the string it was cut
	// from would pin that whole string in memory.
	backing := strings.Repeat("y", 256<<10) + "\nshort_marker_hit\n" + strings.Repeat("z", 256<<10)
	bStart := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	bEnd := bStart + uintptr(len(backing))
	idx := strings.Index(backing, "short_marker_hit")
	sub := backing[idx : idx+len("short_marker_hit")]

	a, err := newGrepAccum("short_marker_hit", false, 10, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	a.emitLine("big.log", "big.log", false, 1, ":", sub)
	if len(a.rows) != 1 {
		t.Fatalf("rows = %+v, want 1 row", a.rows)
	}
	rowPtr := uintptr(unsafe.Pointer(unsafe.StringData(a.rows[0].Text)))
	if rowPtr >= bStart && rowPtr < bEnd {
		t.Fatalf("row.Text aliases large backing string (ptr=0x%x in [0x%x, 0x%x))", rowPtr, bStart, bEnd)
	}
}

func TestGrepStream_ClippedContextLineSetsResultTruncatedOnlyWhenEmitted(t *testing.T) {
	t.Parallel()

	// Share one context width across both cases so the 1 MiB line is guaranteed
	// to exceed grepRetainedBytes/(ctxWidth+1) (~762 KiB) and get clipped in both.
	const ctxWidth = 10
	longLine := strings.Repeat("a", 1<<20)
	if len(longLine) <= grepRetainedBytes/(ctxWidth+1) {
		t.Fatalf("test setup: longLine len %d must exceed context share %d", len(longLine), grepRetainedBytes/(ctxWidth+1))
	}

	// 1. Clipped line immediately precedes the match -> emitted -> resultTruncated() must be true.
	aEmitted, err := newGrepAccum("ERROR_MARKER", false, 100, "content", ctxWidth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aEmitted.feedLargeFile(t.Context(), strings.NewReader(longLine+"\nERROR_MARKER\n")); err != nil {
		t.Fatal(err)
	}
	if !aEmitted.resultTruncated() {
		t.Fatal("expected resultTruncated()=true when a clipped before-context line is emitted")
	}

	// 2. Clipped line is pushed out of the 10-line ring before the match -> NOT emitted -> resultTruncated() stays false.
	aEvicted, err := newGrepAccum("ERROR_MARKER", false, 100, "content", ctxWidth)
	if err != nil {
		t.Fatal(err)
	}
	body := longLine + "\n" + strings.Repeat("filler\n", ctxWidth+2) + "ERROR_MARKER\n"
	if _, err := aEvicted.feedLargeFile(t.Context(), strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if aEvicted.resultTruncated() {
		t.Fatal("expected resultTruncated()=false when clipped line was evicted before the match")
	}
}
