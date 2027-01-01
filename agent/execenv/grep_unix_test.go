//go:build linux || darwin

package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/internal/testwait"
)

// Not parallel: it stubs the package-wide secureBrowseWalkDir walker.
func TestGrepStopsWhenContextIsCanceled(t *testing.T) {
	root := realTempDir(t)
	mkdirAll(t, filepath.Join(root, "nested"))
	writeTestFile(t, filepath.Join(root, "nested", "match.txt"), "needle\n")

	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = resolvePolicy(t, sandbox.ModeRestricted, filepath.Dir(root), root)
	t.Cleanup(env.Cleanup)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	walk := secureBrowseWalkDir
	secureBrowseWalkDir = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
		return walk(fsys, name, func(path string, entry fs.DirEntry, err error) error {
			if path == "." {
				cancel()
			}
			return fn(path, entry, err)
		})
	}
	t.Cleanup(func() { secureBrowseWalkDir = walk })

	_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Grep error = %v, want context.Canceled", err)
	}
}

// Not parallel: it stubs the package-wide grepWalk walker.
func TestUnsandboxedGrepStopsWhenContextIsCanceled(t *testing.T) {
	root := realTempDir(t)
	writeTestFile(t, filepath.Join(root, "match.txt"), "needle\n")

	env := NewLocalExecutionEnvironment(root)
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	walk := grepWalk
	grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
		return walk(fsys, name, func(path string, entry fs.DirEntry, err error) error {
			if path == "." {
				cancel()
			}
			return fn(path, entry, err)
		})
	}
	t.Cleanup(func() { grepWalk = walk })

	_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Grep error = %v, want context.Canceled", err)
	}
}

// A search cancelled while ripgrep runs reports the cancellation and no text, so
// the result cannot read as "no matches".
func TestGrepRipgrepStopsWhenContextIsCanceled(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"content", "files_with_matches"} {
		t.Run(mode, func(t *testing.T) {
			root := realTempDir(t)
			rg := filepath.Join(root, "rg")
			if err := os.WriteFile(rg, []byte("#!/bin/sh\n: > .rg-started\ntrap 'exit 130' TERM INT\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			env := NewLocalExecutionEnvironment(root)
			env.lookPath = func(string) (string, error) { return rg, nil }
			t.Cleanup(env.Cleanup)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var got string
			done := make(chan error, 1)
			go func() {
				var err error
				got, err = env.Grep(ctx, "needle", root, "", false, 100, mode)
				done <- err
			}()
			testwait.Until(t, "ripgrep to start", func() bool {
				select {
				case err := <-done:
					t.Fatalf("ripgrep command exited before cancellation: %v", err)
				default:
				}
				_, err := os.Stat(filepath.Join(root, ".rg-started"))
				return err == nil
			})
			cancel()

			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) || got != "" {
					t.Fatalf("cancelled Grep = %q, %v, want no text and context.Canceled", got, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ripgrep Grep did not stop after context cancellation")
			}
		})
	}
}

// writeIgnoredTreeRg writes a fake ripgrep whose --files listings report one
// visible file (so the oversize count is zero) and whose search finds nothing.
// cappedExit is the status the --max-filesize listing exits with; 0 makes it
// succeed.
func writeIgnoredTreeRg(t *testing.T, root string, cappedExit int) string {
	t.Helper()
	rg := filepath.Join(root, "rg")
	script := fmt.Sprintf(`#!/bin/sh
files=0
capped=0
for arg in "$@"; do
	case "$arg" in
	--files) files=1 ;;
	--max-filesize) capped=1 ;;
	*) : ;;
	esac
done
if [ "$files" = 1 ]; then
	if [ "$capped" = 1 ] && [ %d -ne 0 ]; then exit %d; fi
	printf 'visible.txt\000'
	exit 0
fi
exit 1
`, cappedExit, cappedExit)
	if err := os.WriteFile(rg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return rg
}

// An empty grep must read the same whether or not ripgrep is installed: the
// native walk says how many gitignored paths it skipped, and the rg arm asks
// that same walk so the count means the same thing on both arms (#4222).
func TestRgArmReportsTheExcludedPathsNoteForAnEmptySearch(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".gitignore"), "build/\n*.log\n")
	mkdirAll(t, filepath.Join(root, "build"))
	for _, name := range []string{"build/a.txt", "build/b.txt", "visible.txt", "skip.log"} {
		writeTestFile(t, filepath.Join(root, filepath.FromSlash(name)), "nothing here\n")
	}

	native := NewLocalExecutionEnvironment(root)
	defer native.Cleanup()
	native.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	want, err := native.Grep(t.Context(), "nomatch", root, "", false, 100, "content")
	if err != nil {
		t.Fatalf("native Grep: %v", err)
	}

	withRg := NewLocalExecutionEnvironment(root)
	defer withRg.Cleanup()
	rg := writeIgnoredTreeRg(t, root, 0)
	withRg.lookPath = func(string) (string, error) { return rg, nil }
	got, err := withRg.Grep(t.Context(), "nomatch", root, "", false, 100, "content")
	if err != nil {
		t.Fatalf("rg-arm Grep: %v", err)
	}

	if want == "" {
		t.Fatal("native search returned a bare empty result; the test fixture does not exercise the exclusion note")
	}
	if got != want {
		t.Fatalf("rg-arm empty result differs from the native arm:\nrg:     %q\nnative: %q", got, want)
	}
}

// The counts are independent disclosures: a failed oversize listing must not
// suppress the exclusion note the native walk can still supply.
func TestRgArmKeepsTheExclusionNoteWhenTheOversizeListingFails(t *testing.T) {
	root := t.TempDir()
	rg := writeIgnoredTreeRg(t, root, 2)
	writeTestFile(t, filepath.Join(root, ".gitignore"), "*.log\n")
	for _, name := range []string{"visible.txt", "skip.log"} {
		writeTestFile(t, filepath.Join(root, name), "nothing here\n")
	}
	native := NewLocalExecutionEnvironment(root)
	defer native.Cleanup()
	native.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	want, err := native.Grep(t.Context(), "nomatch", root, "", false, 100, "content")
	if err != nil {
		t.Fatalf("native Grep: %v", err)
	}
	if want == "" {
		t.Fatal("native search returned a bare empty result; the test fixture does not exercise the exclusion note")
	}

	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return rg, nil }

	got, err := env.Grep(t.Context(), "nomatch", root, "", false, 100, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if got != want {
		t.Fatalf("rg-arm result with a failed oversize listing differs from the native arm:\nrg:     %q\nnative: %q", got, want)
	}
}

// The count comes from the native ignore engine, so an ignored directory is
// one excluded path (not one per file) and a .ignore file is not native
// grep's rule at all.
func TestCountNativeExcludedCountsTheNativeWalk(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".gitignore"), "build/\n*.log\n")
	writeTestFile(t, filepath.Join(root, ".ignore"), "secret.txt\n")
	mkdirAll(t, filepath.Join(root, "build"))
	for _, name := range []string{"build/a.txt", "build/b.txt", "skip.log", "visible.txt", "secret.txt"} {
		writeTestFile(t, filepath.Join(root, name), "nothing here\n")
	}

	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	got, err := env.countNativeExcluded(t.Context(), root, nil)
	if err != nil {
		t.Fatalf("countNativeExcluded: %v", err)
	}
	if got != 2 {
		t.Fatalf("countNativeExcluded = %d, want 2 (build once, skip.log once)", got)
	}
}

// A glob filter that names a gitignored file surfaces it (#6201), so it is no
// longer a path "the default rules skipped" and must leave the exclusion
// tally the rg arm's no-match note reports — the count honors the override
// exactly like the search does.
func TestCountNativeExcludedHonorsTheGlobOverride(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".gitignore"), "build/\n*.log\n")
	mkdirAll(t, filepath.Join(root, "build"))
	for _, name := range []string{"build/a.txt", "skip.log", "visible.txt"} {
		writeTestFile(t, filepath.Join(root, name), "nothing here\n")
	}

	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	without, err := env.countNativeExcluded(t.Context(), root, nil)
	if err != nil {
		t.Fatalf("countNativeExcluded(no filter): %v", err)
	}
	if without != 2 {
		t.Fatalf("countNativeExcluded(no filter) = %d, want 2 (build once, skip.log once)", without)
	}
	with, err := env.countNativeExcluded(t.Context(), root, []string{"skip.log"})
	if err != nil {
		t.Fatalf("countNativeExcluded(skip.log): %v", err)
	}
	if with != without-1 {
		t.Fatalf("countNativeExcluded(skip.log) = %d, want %d: the glob-named gitignored file must leave the tally, the pruned build/ must stay in it", with, without-1)
	}
}

// GrepConfinedFiles and grepNativeSkipping never search a file skip names, so
// the file neither appears in the output nor uses up the result cap; a file
// whose name merely starts like it is searched.
func TestGrepSkipping(t *testing.T) {
	t.Parallel()
	confinedRoot := t.TempDir()
	confined, err := NewConfinedFileEnvironment(confinedRoot, "scope")
	if err != nil {
		t.Fatal(err)
	}
	defer confined.Cleanup()
	plain := NewLocalExecutionEnvironment(t.TempDir())
	for _, tc := range []struct {
		name string
		env  *LocalExecutionEnvironment
		grep func(dir string, maxResults int, skip func(rel string) bool) (string, error)
	}{
		{
			name: "confined",
			env:  confined,
			grep: func(dir string, maxResults int, skip func(rel string) bool) (string, error) {
				return confined.GrepConfinedFiles(t.Context(), "needle", dir, "", false, maxResults, "files_with_matches", 0, skip)
			},
		},
		{
			name: "plain",
			env:  plain,
			grep: func(dir string, maxResults int, skip func(rel string) bool) (string, error) {
				return plain.grepNativeSkipping(t.Context(), "needle", dir, "", false, maxResults, "files_with_matches", 0, skip)
			},
		},
	} {
		dir := tc.env.WorkingDirectory()
		for _, file := range []string{"A.md", "A.md-1-x.md", "b.md"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("needle\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		skip := func(rel string) bool { return rel == "A.md" }
		got, err := tc.grep(dir, 100, skip)
		if want := "A.md-1-x.md\nb.md"; err != nil || got != want {
			t.Fatalf("%s: got %q, %v; want %q", tc.name, got, err, want)
		}
		got, err = tc.grep(dir, 1, skip)
		if want := searchresult.WithNotes("A.md-1-x.md", grepTruncationNote(1)); err != nil || got != want {
			t.Fatalf("%s capped: got %q, %v; want %q", tc.name, got, err, want)
		}
	}
}

func scriptedRgEnv(t *testing.T, root string, budget *time.Duration, rt *scriptedExitRuntime) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(root)
	env.EnvPolicy = EnvPolicyNone
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }
	env.grepTimeout = budget
	env.commandFactory = rt
	t.Cleanup(env.Cleanup)
	return env
}

// TestGrepDefaultBudget pins the 30-second ordinary grep budget on both arms:
// an 11-second search exceeds the 10-second confined budget.
// Not parallel: its native fallback stubs the package-wide grepWalk walker.
func TestGrepDefaultBudget(t *testing.T) {
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")

	t.Run("ripgrep", func(t *testing.T) {
		env := scriptedRgEnv(t, root, nil, &scriptedExitRuntime{
			code:        0,
			delay:       11 * time.Second,
			earlyStdout: matchPath + "\x00",
		})
		synctest.Test(t, func(t *testing.T) {
			got, err := env.Grep(context.Background(), "needle", root, "", false, 100, "files_with_matches")
			if err != nil || got != "a.txt" {
				t.Fatalf("Grep under default budget = (%q, %v), want (%q, nil)", got, err, "a.txt")
			}
		})
	})

	t.Run("native fallback", func(t *testing.T) {
		env := NewLocalExecutionEnvironment(root)
		env.EnvPolicy = EnvPolicyNone
		env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
		t.Cleanup(env.Cleanup)
		walk := grepWalk
		t.Cleanup(func() { grepWalk = walk })
		synctest.Test(t, func(t *testing.T) {
			grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
				time.Sleep(11 * time.Second)
				return walk(fsys, name, fn)
			}
			got, err := env.Grep(context.Background(), "needle", matchPath, "", false, 100, "content")
			if err != nil || got != "1:needle" {
				t.Fatalf("native Grep under default budget = (%q, %v), want (%q, nil)", got, err, "1:needle")
			}
		})
	})
}

// TestRipgrepTimeoutKeepsCompleteMatches covers the timeout result rule on the
// rg arm: complete retained records come back with the timeout note and
// truncated=true, while an interrupted tail record is left out.
func TestRipgrepTimeoutKeepsCompleteMatches(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	budget := 25 * time.Millisecond

	for _, tc := range []struct {
		name      string
		mode      string
		dir       string
		early     string
		wantText  string
		wantPath  string
		wantLine  int
		wantCount int
	}{
		{
			name:     "directory files_with_matches",
			mode:     "files_with_matches",
			dir:      root,
			early:    matchPath + "\x00",
			wantText: "a.txt",
			wantPath: "a.txt",
		},
		{
			name:     "directory content with cut tail",
			mode:     "content",
			dir:      root,
			early:    matchPath + "\x001:needle\n" + root + "/b.tx",
			wantText: "a.txt:1:needle",
			wantPath: "a.txt",
			wantLine: 1,
		},
		{
			name:      "directory count",
			mode:      "count",
			dir:       root,
			early:     matchPath + "\x002\n",
			wantText:  "a.txt:2",
			wantPath:  "a.txt",
			wantCount: 2,
		},
		{
			name:     "named file content",
			mode:     "content",
			dir:      matchPath,
			early:    "1:needle\n",
			wantText: "1:needle",
			wantPath: "a.txt",
			wantLine: 1,
		},
		{
			name:     "named file files_with_matches",
			mode:     "files_with_matches",
			dir:      matchPath,
			early:    matchPath + "\x00",
			wantText: "a.txt",
			wantPath: "a.txt",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{
				code:        0,
				delay:       4 * budget,
				earlyStdout: tc.early,
			})

			synctest.Test(t, func(t *testing.T) {
				res, err := env.GrepStructured(context.Background(), "needle", tc.dir, "", false, 100, tc.mode)
				if err != nil {
					t.Fatalf("GrepStructured = %q, %v; want recovered partial result", res.Text, err)
				}
				entries, notes := searchresult.Split(res.Text)
				if entries != tc.wantText {
					t.Fatalf("entries = %q, want %q", entries, tc.wantText)
				}
				if strings.Count(notes, searchresult.GrepTimeoutNote) != 1 {
					t.Fatalf("notes = %q, want one %q", notes, searchresult.GrepTimeoutNote)
				}
				if !res.Truncated {
					t.Fatal("Truncated = false, want true")
				}
				if len(res.Rows) != 1 {
					t.Fatalf("rows = %+v, want one row", res.Rows)
				}
				row := res.Rows[0]
				if row.Path != tc.wantPath || row.Line != tc.wantLine || row.Count != tc.wantCount || row.IsContext {
					t.Fatalf("row = %+v, want path=%q line=%d count=%d non-context", row, tc.wantPath, tc.wantLine, tc.wantCount)
				}
			})
		})
	}
}

// TestGrepTimeoutWithoutUsableMatch requires a short actionable error with no
// raw stream bytes and no rows when the timeout leaves only fragments,
// context, separators or no output at all. Caller deadline/cancel cases in
// the table instead return empty results with the caller's own error.
func TestGrepTimeoutWithoutUsableMatch(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	budget := 25 * time.Millisecond

	for _, tc := range []struct {
		name    string
		mode    string
		dir     string
		early   string
		ctxTTL  time.Duration
		cancel  bool
		wantErr error
	}{
		{name: "empty output", mode: "content", dir: root, wantErr: context.DeadlineExceeded},
		{name: "partial path", mode: "content", dir: root, early: matchPath + "/", wantErr: context.DeadlineExceeded},
		{name: "incomplete payload", mode: "content", dir: root, early: matchPath + "\x001:need", wantErr: context.DeadlineExceeded},
		{name: "incomplete count", mode: "count", dir: root, early: matchPath + "\x002", wantErr: context.DeadlineExceeded},
		{name: "context only", mode: "content", dir: root, early: matchPath + "\x001-before\n", wantErr: context.DeadlineExceeded},
		{name: "named file partial payload", mode: "content", dir: matchPath, early: "1:need", wantErr: context.DeadlineExceeded},
		{name: "named files partial path", mode: "files_with_matches", dir: matchPath, early: matchPath + "/", wantErr: context.DeadlineExceeded},
		{name: "caller deadline after row", mode: "content", dir: root, early: matchPath + "\x001:needle\n", ctxTTL: 10 * time.Millisecond, wantErr: context.DeadlineExceeded},
		{name: "caller cancel after row", mode: "content", dir: root, early: matchPath + "\x001:needle\n", ctxTTL: 10 * time.Millisecond, cancel: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{
				code:        0,
				delay:       4 * budget,
				earlyStdout: tc.early,
			})

			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				if tc.ctxTTL > 0 {
					if tc.cancel {
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						defer cancel()
						go func() {
							time.Sleep(tc.ctxTTL)
							cancel()
						}()
					} else {
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, tc.ctxTTL)
						defer cancel()
					}
				}
				res, err := env.GrepStructured(ctx, "needle", tc.dir, "", false, 100, tc.mode)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("GrepStructured error = %v, want %v", err, tc.wantErr)
				}
				if len(res.Rows) != 0 || res.Truncated {
					t.Fatalf("GrepStructured result = %+v, want no rows and not truncated", res)
				}
				if tc.ctxTTL > 0 {
					if res.Text != "" {
						t.Fatalf("caller-stopped result text = %q, want empty", res.Text)
					}
					return
				}
				if res.Text != grepTimeoutNoRowsSummary {
					t.Fatalf("result text = %q, want %q", res.Text, grepTimeoutNoRowsSummary)
				}
				if strings.ContainsRune(res.Text, 0) {
					t.Fatalf("result text leaked NUL bytes: %q", res.Text)
				}
			})
		})
	}
}

// TestNativeGrepTimeoutAfterMatch covers the native walk on an expired budget:
// emitted rows survive as ordinary results with the timeout note; count mode
// never invents a count before EOF; and no usable row returns the short error.
// Not parallel: it stubs the package-wide grepWalk and secureBrowseWalkDir walkers.
func TestNativeGrepTimeoutAfterMatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sandboxed bool
		mode      string
		aContent  string
		wantText  string
		wantPath  string
		wantLine  int
		wantCount int
	}{
		{name: "unsandboxed content after match", mode: "content", aContent: "needle\n", wantText: "a.txt:1:needle", wantPath: "a.txt", wantLine: 1},
		{name: "unsandboxed count after file EOF", mode: "count", aContent: "needle\n", wantText: "a.txt:1", wantPath: "a.txt", wantCount: 1},
		{name: "sandboxed content after match", sandboxed: true, mode: "content", aContent: "needle\n", wantText: "a.txt:1:needle", wantPath: "a.txt", wantLine: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := realTempDir(t)
			writeTestFile(t, filepath.Join(root, "a.txt"), tc.aContent)
			writeTestFile(t, filepath.Join(root, "b.txt"), "needle\n")
			env := NewLocalExecutionEnvironment(root)
			env.EnvPolicy = EnvPolicyNone
			if tc.sandboxed {
				env.Sandbox = resolvePolicy(t, sandbox.ModeRestricted, filepath.Dir(root), root)
			} else {
				env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
			}
			budget := 25 * time.Millisecond
			env.grepTimeout = &budget
			t.Cleanup(env.Cleanup)

			walk := grepWalk
			secureWalk := secureBrowseWalkDir
			t.Cleanup(func() {
				grepWalk = walk
				secureBrowseWalkDir = secureWalk
			})
			delayWalk := func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
				return walk(fsys, name, func(p string, d fs.DirEntry, err error) error {
					if p == "b.txt" && err == nil {
						time.Sleep(4 * budget)
					}
					return fn(p, d, err)
				})
			}
			synctest.Test(t, func(t *testing.T) {
				if tc.sandboxed {
					secureBrowseWalkDir = delayWalk
				} else {
					grepWalk = delayWalk
				}

				res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 100, tc.mode)
				if err != nil {
					t.Fatalf("GrepStructured = %q, %v; want recovered partial result", res.Text, err)
				}
				entries, notes := searchresult.Split(res.Text)
				if entries != tc.wantText {
					t.Fatalf("entries = %q, want %q", entries, tc.wantText)
				}
				if strings.Count(notes, searchresult.GrepTimeoutNote) != 1 {
					t.Fatalf("notes = %q, want one %q", notes, searchresult.GrepTimeoutNote)
				}
				if !res.Truncated || len(res.Rows) != 1 {
					t.Fatalf("result = %+v, want one row and truncated=true", res)
				}
				row := res.Rows[0]
				if row.Path != tc.wantPath || row.Line != tc.wantLine || row.Count != tc.wantCount || row.IsContext {
					t.Fatalf("row = %+v, want path=%q line=%d count=%d non-context", row, tc.wantPath, tc.wantLine, tc.wantCount)
				}
			})
		})
	}
}

type deadlineAfterWindowReader struct {
	window []byte
	ctx    context.Context
	reads  int
}

func (r *deadlineAfterWindowReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		return copy(p, r.window), nil
	}
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *deadlineAfterWindowReader) Seek(int64, int) (int64, error) { return 0, nil }

// TestNativeGrepCountTimeoutBeforeEOFDoesNotPublishCount feeds one matching
// window through feedLargeFile and expires the budget before EOF: count mode
// must not publish the partial count, and native timeout handling must return
// the deadline error with no count row.
// Not parallel: stubGrepStreamWindowBytes swaps the package's window.
func TestNativeGrepCountTimeoutBeforeEOFDoesNotPublishCount(t *testing.T) {
	stubGrepStreamWindowBytes(t, 32)
	a, err := newGrepAccum("needle", false, 100, "count", 0)
	if err != nil {
		t.Fatal(err)
	}
	a.namedFile = true
	a.namedFilePath = "big.log"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	src := &deadlineAfterWindowReader{window: []byte("needle line\n"), ctx: ctx}
	_, feedErr := a.feedLargeFile(ctx, src)
	if !errors.Is(feedErr, context.DeadlineExceeded) {
		t.Fatalf("feedLargeFile error = %v, want context.DeadlineExceeded", feedErr)
	}
	if len(a.rows) != 0 {
		t.Fatalf("partial count published before EOF: rows = %+v", a.rows)
	}
	res, err := finishNativeGrep(context.Background(), "count", a.structured(a.finish()), feedErr)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("native timeout handling error = %v, want context.DeadlineExceeded", err)
	}
	if len(res.Rows) != 0 || res.Truncated || res.Text != grepTimeoutNoRowsSummary {
		t.Fatalf("native timeout result = %+v, want no rows and timeout summary", res)
	}
}

// TestRipgrepTimeoutRequiresUsableMatchAfterMaxResultsSlice covers a real match
// beyond the leading context when max_results keeps only that context line:
// usability is checked on the entries actually delivered after the line cap,
// so the capped timeout returns the short deadline error; raising max_results
// to include the match returns both lines with the timeout note.
func TestRipgrepTimeoutRequiresUsableMatchAfterMaxResultsSlice(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	budget := 25 * time.Millisecond
	env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{
		code:        0,
		delay:       4 * budget,
		earlyStdout: matchPath + "\x001-before\n" + matchPath + "\x003:needle\n",
	})

	synctest.Test(t, func(t *testing.T) {
		res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 1, "content", 1)
		if !errors.Is(err, context.DeadlineExceeded) || res.Text != grepTimeoutNoRowsSummary || len(res.Rows) != 0 || res.Truncated {
			t.Fatalf("capped timeout result = %+v, %v; want short deadline error with no rows", res, err)
		}

		res, err = env.GrepStructured(context.Background(), "needle", root, "", false, 2, "content", 1)
		if err != nil {
			t.Fatalf("GrepStructured with match retained = %q, %v; want timeout partial success", res.Text, err)
		}
		entries, notes := searchresult.Split(res.Text)
		if entries != "a.txt-1-before\na.txt:3:needle" {
			t.Fatalf("entries = %q, want the context line and match", entries)
		}
		if strings.Count(notes, searchresult.GrepTimeoutNote) != 1 || !res.Truncated {
			t.Fatalf("notes = %q, Truncated=%v; want timeout note and true", notes, res.Truncated)
		}
	})
}

// TestRipgrepTimeoutExactByteCapIsNotRetainedTruncation gates the retained-byte
// note on bytes past the cap, not on the capture reaching it exactly.
// Not parallel: stubGrepRetainedBytes shrinks the package-wide retained byte budget.
func TestRipgrepTimeoutExactByteCapIsNotRetainedTruncation(t *testing.T) {
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	record := matchPath + "\x001:needle\n"
	stubGrepRetainedBytes(t, len(record))
	budget := 25 * time.Millisecond
	env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{code: 0, delay: 4 * budget, earlyStdout: record})

	synctest.Test(t, func(t *testing.T) {
		res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 100, "content")
		if err != nil {
			t.Fatalf("GrepStructured = %q, %v; want timeout partial success", res.Text, err)
		}
		entries, notes := searchresult.Split(res.Text)
		if entries != "a.txt:1:needle" {
			t.Fatalf("entries = %q, want match", entries)
		}
		if strings.Contains(notes, "retained-output cap") {
			t.Fatalf("notes = %q, want no false retained-byte truncation note", notes)
		}
		if strings.Count(notes, searchresult.GrepTimeoutNote) != 1 {
			t.Fatalf("notes = %q, want one timeout note", notes)
		}
	})
}

// TestRipgrepTimeoutCapsContiguousBoundaryRecords covers a complete record
// spanning the retained head/window boundary when max_results keeps only the
// earliest sorted match, while disclosing the retained-byte cut and timeout.
// Not parallel: stubGrepRetainedBytes shrinks the package-wide retained byte budget.
func TestRipgrepTimeoutCapsContiguousBoundaryRecords(t *testing.T) {
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	bigPath := filepath.Join(root, "big.txt")
	capBytes := len(bigPath) + 1
	bigRecord := bigPath + "\x001:" + strings.Repeat("x", 200) + "\n"
	stubGrepRetainedBytes(t, capBytes)
	budget := 25 * time.Millisecond
	env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{
		code:        0,
		delay:       4 * budget,
		earlyStdout: bigRecord + matchPath + "\x001:needle\n",
	})

	synctest.Test(t, func(t *testing.T) {
		res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 1, "content")
		if err != nil {
			t.Fatalf("GrepStructured = %q, %v; want recovered tail match", res.Text, err)
		}
		entries, notes := searchresult.Split(res.Text)
		if entries != "a.txt:1:needle" {
			t.Fatalf("entries = %q, want tail match only", entries)
		}
		if !strings.Contains(notes, "retained-output cap") || strings.Count(notes, searchresult.GrepTimeoutNote) != 1 {
			t.Fatalf("notes = %q, want retained-byte note then timeout note", notes)
		}
		if len(res.Rows) != 1 || res.Rows[0].Path != "a.txt" || res.Rows[0].Line != 1 {
			t.Fatalf("rows = %+v, want one a.txt line 1 row", res.Rows)
		}
	})
}

// TestGrepRgNonExitWaitErrorRemainsFailure requires an actual child exit
// status of 1 for the no-match branch: a synthesized 1 from a pipe-copy error
// must remain a failure, not an empty success.
func TestGrepRgNonExitWaitErrorRemainsFailure(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	env := scriptedRgEnv(t, root, nil, &scriptedExitRuntime{waitErr: errors.New("pipe copy failed")})

	res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 100, "content")
	if err == nil || !strings.Contains(err.Error(), "pipe copy failed") {
		t.Fatalf("GrepStructured error = %v, want original pipe copy failure", err)
	}
	if res.Text != "grep failed: pipe copy failed" || len(res.Rows) != 0 || res.Truncated {
		t.Fatalf("GrepStructured result = %+v, want failure summary with no rows", res)
	}
}

// TestGrepRgListFilesNonExitWaitErrorFails requires an actual child exit
// status for the listing's no-match exit 1 too: a synthesized 1 from a
// pipe-copy failure must propagate rather than look like a completed listing.
func TestGrepRgListFilesNonExitWaitErrorFails(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	env := scriptedRgEnv(t, root, nil, &scriptedExitRuntime{waitErr: errors.New("listing copy failed")})

	n, err := env.grepRgListFiles(context.Background(), "/fixture/rg", root, nil)
	if err == nil || !strings.Contains(err.Error(), "listing copy failed") {
		t.Fatalf("grepRgListFiles = (%d, %v), want the original pipe failure", n, err)
	}
}

// TestGrepRgStopsAtRetainedCap verifies rg is terminated once the retained cap
// and tail window have arrived, rather than scanning the rest of a large
// match stream. The fixture touches marker only after cat finishes emitting a
// stream past the retained cap, then blocks before the marker command so
// termination is deterministic.
func TestGrepRgStopsAtRetainedCap(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := realTempDir(t)
	var stream bytes.Buffer
	record := filepath.Join(root, "f.txt") + "\x001:needle\n"
	for stream.Len() < 256<<10 {
		stream.WriteString(record)
	}
	rec := filepath.Join(t.TempDir(), "records.bin")
	if err := os.WriteFile(rec, stream.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "finished")
	exe := filepath.Join(t.TempDir(), "rg")
	writeExecFixture(t, exe, "#!/bin/sh\nfor arg in \"$@\"; do [ \"$arg\" = \"--files\" ] && exit 1; done\ncat "+shellQuotePath(rec)+"\nsleep 2\ntouch "+shellQuotePath(marker)+"\n")
	env := rgFakeRgEnv(t, root, exe)

	got, err := env.Grep(context.Background(), "needle", root, "", false, 1000, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("rg ran past the retained cap (marker stat: %v)", statErr)
	}
	_, notes := searchresult.Split(got)
	if !strings.Contains(notes, "retained-output cap") {
		t.Fatalf("capped result did not disclose the retained cap: %q", notes)
	}
	if !strings.Contains(notes, "records collected before the search stopped") || strings.Contains(notes, "the stream's last") {
		t.Fatalf("capped tail note = %q, want the stopped-search tail label", notes)
	}
}

// TestGrepRgDoesNotStopInsideOversizedFirstRecord covers an oversized first
// record that alone exceeds cap+tail: early stop must wait until retained
// output can show a complete record, letting later short matches arrive.
func TestGrepRgDoesNotStopInsideOversizedFirstRecord(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := realTempDir(t)
	bigPath := filepath.Join(root, "big.txt")
	shortPath := filepath.Join(root, "later.txt")
	fixtureDir := t.TempDir()
	prefix := filepath.Join(fixtureDir, "prefix")
	payload := filepath.Join(fixtureDir, "payload")
	suffix := filepath.Join(fixtureDir, "suffix")
	writeTestFile(t, prefix, bigPath+"\x001:")
	if err := os.WriteFile(payload, bytes.Repeat([]byte("x"), 160<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, suffix, "\n"+shortPath+"\x001:short\n")
	exe := filepath.Join(t.TempDir(), "rg")
	writeExecFixture(t, exe, "#!/bin/sh\nfor arg in \"$@\"; do [ \"$arg\" = \"--files\" ] && exit 1; done\ncat "+shellQuotePath(prefix)+"\ncat "+shellQuotePath(payload)+"\nsleep 0.2\ncat "+shellQuotePath(suffix)+"\n")
	env := rgFakeRgEnv(t, root, exe)

	res, err := env.GrepStructured(context.Background(), "short", root, "", false, 1, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if !strings.Contains(res.Text, "later.txt:1:short") {
		t.Fatalf("result lost later short match after oversized first record: %q", res.Text)
	}
	if !res.Truncated || len(res.Rows) != 1 || res.Rows[0].Path != "later.txt" || res.Rows[0].Line != 1 || res.Rows[0].Text != "short" {
		t.Fatalf("recovered rows = %+v, Truncated=%v; want one later.txt match row capped at max_results=1", res.Rows, res.Truncated)
	}
}

// TestGrepRgDoesNotStopOnLeadingContextBeforeOversizedMatch covers a leading
// context record followed by a huge matching record and a later short match:
// context alone must not satisfy the stop rule, so the rolling tail retains the
// later complete match instead of stopping inside the oversized line.
func TestGrepRgDoesNotStopOnLeadingContextBeforeOversizedMatch(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := realTempDir(t)
	path := filepath.Join(root, "log.txt")
	fixtureDir := t.TempDir()
	prefix := filepath.Join(fixtureDir, "prefix")
	payload := filepath.Join(fixtureDir, "payload")
	suffix := filepath.Join(fixtureDir, "suffix")
	writeTestFile(t, prefix, path+"\x001-before\n"+path+"\x002:needle")
	if err := os.WriteFile(payload, bytes.Repeat([]byte("x"), 160<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, suffix, "\n"+path+"\x004:later\n")
	exe := filepath.Join(t.TempDir(), "rg")
	writeExecFixture(t, exe, "#!/bin/sh\nfor arg in \"$@\"; do [ \"$arg\" = \"--files\" ] && exit 1; done\ncat "+shellQuotePath(prefix)+"\ncat "+shellQuotePath(payload)+"\nsleep 0.2\ncat "+shellQuotePath(suffix)+"\n")
	env := rgFakeRgEnv(t, root, exe)

	got, err := env.Grep(context.Background(), "needle", root, "", false, 100, "content", 1)
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if !strings.Contains(got, "4:later") {
		t.Fatalf("result lost later short match after leading context and oversized match: %q", got)
	}
}

// TestGrepTimeoutKeepsWarningWhenCapReachedWhileDraining: a timeout whose
// stdout copier reaches the cap while draining must stay on the timeout path
// and keep the timeout warning rather than becoming a silent capped success.
func TestGrepTimeoutKeepsWarningWhenCapReachedWhileDraining(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	var late bytes.Buffer
	record := matchPath + "\x001:needle\n"
	for late.Len() < 256<<10 {
		late.WriteString(record)
	}
	budget := 25 * time.Millisecond
	env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{
		code:       0,
		delay:      4 * budget,
		lateStdout: late.String(),
	})

	synctest.Test(t, func(t *testing.T) {
		res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 100, "content")
		if err != nil {
			t.Fatalf("GrepStructured = %q, %v; want timeout partial result", res.Text, err)
		}
		entries, notes := searchresult.Split(res.Text)
		if entries == "" || !strings.Contains(entries, "a.txt:1:needle") {
			t.Fatalf("entries = %q, want retained match rows", entries)
		}
		if strings.Count(notes, searchresult.GrepTimeoutNote) != 1 {
			t.Fatalf("notes = %q, want the timeout warning even though the cap was reached while draining", notes)
		}
		if !res.Truncated || len(res.Rows) == 0 {
			t.Fatalf("result = %+v, want truncated partial rows", res)
		}
	})
}

// TestGrepRgOutcomePreservesGenuineFailureAfterCap: capture-initiated
// cancellation is recovered, but a reported timeout stays partial and a
// different command error stays a failure instead of becoming capped success.
func TestGrepRgOutcomePreservesGenuineFailureAfterCap(t *testing.T) {
	t.Parallel()
	partial, completed := grepRgOutcome(context.Canceled, false, true)
	if partial || !completed {
		t.Fatalf("capture cancel outcome = (partial=%v, completed=%v), want (false, true)", partial, completed)
	}
	partial, completed = grepRgOutcome(context.DeadlineExceeded, true, true)
	if !partial || !completed {
		t.Fatalf("timeout after cap outcome = (partial=%v, completed=%v), want (true, true)", partial, completed)
	}
	failure := errors.New("exit status 2")
	partial, completed = grepRgOutcome(failure, false, true)
	if partial || completed {
		t.Fatalf("genuine failure after cap outcome = (partial=%v, completed=%v), want (false, false)", partial, completed)
	}
}

// TestGrepTimeoutRecoversRecordSplitAcrossRetainedBoundary: a complete match
// record whose bytes straddle the head and contiguous tail window must be
// recovered from their join rather than trimmed away on both sides.
func TestGrepTimeoutRecoversRecordSplitAcrossRetainedBoundary(t *testing.T) {
	// Not parallel: shrinks the package-wide byte budget.
	stubGrepRetainedBytes(t, 512)
	root := realTempDir(t)
	matchPath := filepath.Join(root, "a.txt")
	writeTestFile(t, matchPath, "needle\n")
	early := matchPath + "\x001-before\n" + matchPath + "\x002:needle" + strings.Repeat("x", 700) + "\n"
	budget := 25 * time.Millisecond
	env := scriptedRgEnv(t, root, &budget, &scriptedExitRuntime{
		code:        0,
		delay:       4 * budget,
		earlyStdout: early,
	})

	synctest.Test(t, func(t *testing.T) {
		res, err := env.GrepStructured(context.Background(), "needle", root, "", false, 100, "content", 1)
		if err != nil {
			t.Fatalf("GrepStructured = %q, %v; want recovered spanning match", res.Text, err)
		}
		found := false
		for _, row := range res.Rows {
			if row.Path == "a.txt" && row.Line == 2 && !row.IsContext && strings.HasPrefix(row.Text, "needle") {
				found = true
			}
		}
		if !found {
			t.Fatalf("rows = %+v, want recovered line 2 match spanning the retained boundary", res.Rows)
		}
		entries, notes := searchresult.Split(res.Text)
		if !strings.Contains(entries, "a.txt:2:needle") || strings.Count(notes, searchresult.GrepTimeoutNote) != 1 || !res.Truncated {
			t.Fatalf("result = %q, notes = %q, truncated=%v; want spanning match with timeout note", entries, notes, res.Truncated)
		}
	})
}

// The listing names one real over-cap file, then many paths that do not exist:
// each is stat'd, and only the file counts.
func TestRgListingCountsOnlyOverCapFiles(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes swaps the package's cap.
	root := t.TempDir()
	rg := filepath.Join(root, "rg")
	// The listing prints the over-cap file, then a path that does not exist
	// 65536 times: every one is delimited, so every one is stat'd and
	// dropped.
	// The search directory comes last, after any path-dependent ignore flags.
	script := "#!/bin/sh\nfor dir in \"$@\"; do :; done\nprintf '%s/big.log\\000' \"$dir\"\ni=0\nwhile [ $i -lt 65536 ]; do printf 'missing/%s\\000' \"$i\"; i=$((i+1)); done\n"
	if err := os.WriteFile(rg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "big.log"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	stubGrepMaxFileBytes(t, 64)
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return rg, nil }

	count, err := env.grepRgListFiles(t.Context(), rg, root, nil)
	if err != nil {
		t.Fatalf("large listing: %v", err)
	}
	if want := 1; count != want {
		t.Fatalf("large listing counted %d over-cap paths, want %d: only big.log is over the 64-byte cap", count, want)
	}
}

// The counter itself retains nothing: whatever chunk sizes the listing's bytes
// arrive in, it holds at most one path and one pipe block, and its result does
// not depend on how the stream was split. Materializing the listing instead
// would cost the stream.
func TestRgListingCounterRetainsNothing(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "over"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "under"), make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := grepMaxFileBytes
	grepMaxFileBytes = 64
	t.Cleanup(func() { grepMaxFileBytes = previous })

	// One path split across four writes must count the same as one whole write.
	whole := []byte("over\x00under\x00")
	split := &oversizePathCounter{ctx: t.Context(), base: root}
	for _, chunk := range [][]byte{[]byte("ov"), []byte("er\x00un"), []byte("de"), []byte("r\x00")} {
		if _, err := split.Write(chunk); err != nil {
			t.Fatalf("split write: %v", err)
		}
	}
	one := &oversizePathCounter{ctx: t.Context(), base: root}
	if _, err := one.Write(whole); err != nil {
		t.Fatalf("whole write: %v", err)
	}
	if split.n != one.n || split.n != 1 {
		t.Fatalf("split listing counted %d over-cap paths and the whole listing %d, want 1 each", split.n, one.n)
	}
	if len(split.partial) != 0 || len(one.partial) != 0 {
		t.Fatalf("the counter kept a partial path after the stream ended: %d and %d bytes", len(split.partial), len(one.partial))
	}

	// A stream that never delimits is not a listing of paths. It must fail
	// rather than grow: that buffer is the listing this path exists to never
	// retain.
	unterminated := &oversizePathCounter{ctx: t.Context(), base: root}
	chunk := bytes.Repeat([]byte{'a'}, 4096)
	total := 0
	for range 64 {
		n, err := unterminated.Write(chunk)
		if err != nil {
			t.Fatalf("unterminated write: %v", err)
		}
		total += n
		if len(unterminated.partial) > maxListedPathBytes {
			t.Fatalf("the counter held %d bytes with no delimiter in the stream, past the %d-byte path bound", len(unterminated.partial), maxListedPathBytes)
		}
	}
	if unterminated.failed == nil {
		t.Fatalf("an unterminated %d-byte stream was accepted, want a failure: it is not a listing of paths", total)
	}
}

// A search cancelled while the omission listings run reports the
// cancellation as its error, not successful output: the listings share the
// search's ctx, the second one never starts after the first was cancelled,
// and both ripgrep result branches check ctx before returning (#4574 round
// 6, MEDIUM). The marker file pins the cancel to mid-listing, the same
// deterministic technique TestGrepRipgrepStopsWhenContextIsCanceled uses.
func TestRgArmReportsCancellationDuringTheOmissionListings(t *testing.T) {
	// Not parallel: the marker poll and cancel must observe one search.
	root := t.TempDir()
	rg := filepath.Join(root, "rg")
	marker := rg + ".started"
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n\tcase \"$arg\" in\n\t--files) : > \"$0.started\"; sleep 60 ;;\n\tesac\ndone\n"
	if err := os.WriteFile(rg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return rg, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := env.Grep(ctx, "needle", root, "", false, 100, "content")
		done <- err
	}()
	testwait.Until(t, "the omission listing to start", func() bool {
		select {
		case err := <-done:
			t.Fatalf("search ended before the listing could be cancelled: %v", err)
		default:
		}
		_, err := os.Stat(marker)
		return err == nil
	})
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("search cancelled mid-listing = %v, want context.Canceled", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cancelled search never returned")
	}
}

// TestRgArmCappedSearchStillDisclosesFilesPastTheReadCap: hitting the retained
// output cap stops the match subprocess, but the existing best-effort oversized
// file listing still runs within the remaining search budget so the model is
// told a file was skipped and can be searched directly.
func TestRgArmCappedSearchStillDisclosesFilesPastTheReadCap(t *testing.T) {
	// Not parallel: shrinks package-wide grep caps.
	stubGrepRetainedBytes(t, 512)
	stubGrepMaxFileBytes(t, 64)
	root := t.TempDir()
	small := filepath.Join(root, "small.txt")
	big := filepath.Join(root, "big.log")
	writeTestFile(t, small, "needle\n")
	if err := os.WriteFile(big, bytes.Repeat([]byte("b"), 100), 0o644); err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	record := small + "\x001:needle\n"
	for stream.Len() < 256<<10 {
		stream.WriteString(record)
	}
	rec := filepath.Join(t.TempDir(), "records.bin")
	if err := os.WriteFile(rec, stream.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "rg")
	writeExecFixture(t, exe, "#!/bin/sh\nfiles=0\nfor arg in \"$@\"; do [ \"$arg\" = \"--files\" ] && files=1; done\nif [ \"$files\" = 1 ]; then\n  printf '%s\\000%s\\000' "+shellQuotePath(small)+" "+shellQuotePath(big)+"\n  exit 0\nfi\ncat "+shellQuotePath(rec)+"\n")
	env := NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)
	env.lookPath = func(string) (string, error) { return exe, nil }

	got, err := env.Grep(context.Background(), "needle", root, "", false, 100, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	_, notes := searchresult.Split(got)
	if !strings.Contains(notes, "retained-output cap") {
		t.Fatalf("capped result did not disclose the retained cap: %q", notes)
	}
	if !strings.Contains(notes, grepOversizeNote(1)) {
		t.Fatalf("capped result omitted the oversized-file notice: %q", notes)
	}
}

// writeFakeRg writes a shell-script ripgrep whose --files listings honor
// --max-filesize exactly the way the real one does — the over-cap big.log
// only when no size filter is given, the under-cap small.txt either way —
// and whose search prints one content match in rg's --null shape, or nothing
// at all for the nomatch pattern, so the rg arm's oversize disclosure can be
// tested without the real binary (the same deterministic-rg technique
// TestGrepRipgrepStopsWhenContextIsCanceled uses).
func writeFakeRg(t *testing.T, root string) string {
	t.Helper()
	rg := filepath.Join(root, "rg")
	script := `#!/bin/sh
files=0
capped=0
nomatch=0
dir=
for arg in "$@"; do
	case "$arg" in
	--files) files=1 ;;
	--max-filesize) capped=1 ;;
	--null) ;;
	nomatch) nomatch=1 ;;
	needle) ;;
	*) dir="$arg" ;;
	esac
done
if [ "$files" = 1 ]; then
	if [ "$capped" = 1 ]; then
		printf '%s/small.txt\000' "$dir"
		exit 0
	fi
	printf '%s/small.txt\000%s/big.log\000' "$dir" "$dir"
	exit 0
fi
if [ "$nomatch" = 1 ]; then
	exit 1
fi
printf '%s/small.txt\0001:needle small\n' "$dir"
`
	if err := os.WriteFile(rg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return rg
}

func checkRgArmOversizeResult(t *testing.T, env *LocalExecutionEnvironment, root, pattern, wantEntries string) {
	t.Helper()
	got, err := env.Grep(t.Context(), pattern, root, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(got)
	if entries != wantEntries {
		t.Fatalf("rg-arm search = %q, want entries %q", got, wantEntries)
	}
	if notes == "" {
		t.Error("rg-arm search with an over-cap file omitted the over-cap note")
	}
}

// TestRgArmOversizeNote pins how the rg arm discloses files past the read cap:
// the match and no-match paths, suppression when a capped listing fails, one
// listing and one search launch per search, and the exact result bytes against
// the committed goldens.
func TestRgArmOversizeNote(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes swaps the package's read cap.
	cases := []struct {
		name       string
		script     string
		writeSmall bool
		writeBig   bool
		check      func(t *testing.T, env *LocalExecutionEnvironment, root string)
	}{
		{
			// A directory search on the rg arm leaves over-cap files out just as the
			// native walk does — rg skips them by --max-filesize without a trace in its
			// output — so the rg arm discloses the same omission note finishWalk
			// composes, from ripgrep's own two views of the tree (#4574 round 5, medium
			// 3): the files it lists without the size filter minus the ones it lists
			// with it.
			name:       "directory search with a match discloses over-cap files",
			writeSmall: true,
			writeBig:   true,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				checkRgArmOversizeResult(t, env, root, "needle", "small.txt:1:needle small")
			},
		},
		{
			// The no-match path discloses too: a directory whose only matching files are
			// over-cap must not return an unexplained empty just because ripgrep is
			// installed.
			name:     "directory search with no matches discloses over-cap files",
			writeBig: true,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				checkRgArmOversizeResult(t, env, root, "nomatch", "")
			},
		},
		{
			// A listing that fails is not a listing that came back empty: when the
			// capped listing fails (here it exits 2), the uncapped one's count must not
			// be read as "every candidate oversized" — the note is suppressed, because a
			// best-effort disclosure must not assert a count it could not obtain
			// (#4574 round 8, medium 2).
			name:       "a failed capped listing suppresses the over-cap note",
			writeSmall: true,
			script: `#!/bin/sh
capped=0
files=0
dir=
for arg in "$@"; do
	case "$arg" in
	--files) files=1 ;;
	--max-filesize) capped=1 ;;
	*) dir="$arg" ;;
	esac
done
if [ "$files" = 1 ]; then
	if [ "$capped" = 1 ]; then
		exit 2
	fi
	printf 'small.txt\000big.log\000'
	exit 0
fi
printf '%s/small.txt\0001:needle small\n' "$dir"
`,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				got, err := env.Grep(t.Context(), "needle", root, "", false, 100, "content")
				if err != nil {
					t.Fatal(err)
				}
				entries, notes := searchresult.Split(got)
				if entries != "small.txt:1:needle small" {
					t.Fatalf("search with a failed capped listing = %q, want entries %q", got, "small.txt:1:needle small")
				}
				if notes != "" {
					t.Fatalf("a failed capped listing produced a note anyway: %q, want none — a failed listing is not an empty one", notes)
				}
			},
		},
		{
			// A directory search launches the search plus one listing, and no more: the
			// over-cap count comes from the files the search's own listing names, so it
			// costs one tree walk where it used to cost two (#6426).
			//
			// One listing is the floor for a result that keeps the note. rg publishes no
			// file list alongside search output and reports size skips on stderr only
			// under --debug — which costs far more than the listing it would replace, and
			// whose stderr outgrew the capture cap on an ignore-heavy tree — so there is
			// no way to reach one launch without losing the note. Both result paths pay
			// the second launch, the zero-match one included: a directory whose only
			// matching files are over the cap must not come back as an unexplained empty.
			name:       "one listing and one search launch per search",
			writeSmall: true,
			writeBig:   true,
			script: `#!/bin/sh
files=0
nomatch=0
dir=
for arg in "$@"; do
	case "$arg" in
	--files) files=1 ;;
	--max-filesize) ;;
	--null) ;;
	nomatch) nomatch=1 ;;
	needle) ;;
	*) dir="$arg" ;;
	esac
done
if [ "$files" = 1 ]; then
	printf 'listing\n' >> "@LOG@"
	printf '%s/small.txt\000%s/big.log\000' "$dir" "$dir"
	exit 0
fi
printf 'search\n' >> "@LOG@"
if [ "$nomatch" = 1 ]; then
	exit 1
fi
printf '%s/small.txt\0001:needle small\n' "$dir"
`,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				log := filepath.Join(root, "launches")
				cases := []struct {
					name, pattern string
					// entries are the result's own lines, with the note split off; a
					// search that matched nothing still owes the over-cap note.
					entries string
				}{
					{name: "with matches", pattern: "needle", entries: "small.txt:1:needle small"},
					{name: "with no matches", pattern: "nomatch", entries: ""},
				}
				for _, tc := range cases {
					if err := os.WriteFile(log, nil, 0o644); err != nil {
						t.Fatal(err)
					}
					got, err := env.Grep(t.Context(), tc.pattern, root, "", false, 100, "content")
					if err != nil {
						t.Fatalf("%s: %v", tc.name, err)
					}
					launches, err := os.ReadFile(log)
					if err != nil {
						t.Fatalf("%s: read launch log: %v", tc.name, err)
					}
					search := strings.Count(string(launches), "search\n")
					listing := strings.Count(string(launches), "listing\n")
					if search != 1 {
						t.Fatalf("%s: launched %d ripgrep searches, want 1", tc.name, search)
					}
					if listing != 1 {
						t.Fatalf("%s: launched %d rg listings, want 1: the over-cap count must come from the search's own listing, not a second tree walk", tc.name, listing)
					}
					// The launch is spent on something the caller sees, not on a count
					// that then goes unused: the note survives on both paths.
					if entries, notes := searchresult.Split(got); entries != tc.entries || notes == "" {
						t.Fatalf("%s: result = %q (entries %q, notes %q), want entries %q and the over-cap note", tc.name, got, entries, notes, tc.entries)
					}
				}
			},
		},
		{
			// The over-cap note is part of the result a caller sees, so its bytes are
			// pinned for both the match and the no-match paths: a change that alters the
			// count, the wording, or which path carries it is a behavior change, not an
			// optimization. The goldens were captured from the code as it stands, so this
			// passes before and after any change that keeps the output and fails on one
			// that does not — it is the guard on what the second ripgrep launch buys.
			name:       "match and no-match results match the pinned goldens",
			writeSmall: true,
			writeBig:   true,
			check: func(t *testing.T, env *LocalExecutionEnvironment, root string) {
				for _, tc := range []struct{ name, pattern, golden string }{
					{name: "match", pattern: "needle", golden: "rg-arm-match.txt"},
					{name: "no match", pattern: "nomatch", golden: "rg-arm-nomatch.txt"},
				} {
					got, err := env.Grep(t.Context(), tc.pattern, root, "", false, 100, "content")
					if err != nil {
						t.Fatalf("%s: %v", tc.name, err)
					}
					want, err := os.ReadFile(filepath.Join("testdata", "grepoversize", tc.golden))
					if err != nil {
						t.Fatalf("%s: read golden %s: %v", tc.name, tc.golden, err)
					}
					if got != string(want) {
						t.Fatalf("%s: result drifted from the pinned note.\n got: %q\nwant: %q", tc.name, got, string(want))
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rg := writeFakeRg(t, root)
			if tc.script != "" {
				rg = filepath.Join(root, "rg")
				script := strings.ReplaceAll(tc.script, "@LOG@", filepath.Join(root, "launches"))
				if err := os.WriteFile(rg, []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.writeSmall {
				writeTestFile(t, filepath.Join(root, "small.txt"), "needle small\n")
			}
			if tc.writeBig {
				// The listing names big.log, so the stat the arm takes of it must find a
				// file over the cap: the fixture has to carry what it claims.
				if err := os.WriteFile(filepath.Join(root, "big.log"), make([]byte, 100), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			stubGrepMaxFileBytes(t, 64)
			env := NewLocalExecutionEnvironment(root)
			t.Cleanup(env.Cleanup)
			env.lookPath = func(string) (string, error) { return rg, nil }
			tc.check(t, env, root)
		})
	}
}

// admitReadFD's streamed flag mirrors openRegularFollow's on the sandboxed
// arm: a regular file whose path names pseudo-filesystem content keeps
// O_NONBLOCK — the runtime poller owns the descriptor, so the capped read's
// deadline can interrupt a stream like /proc/kmsg that never yields — while
// an ordinary regular file gets the ordinary blocking descriptor back.
func TestAdmitReadFDKeepsNonblockingForStreamedRegulars(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	pseudo := filepath.Join(root, "pseudo")
	mkdirAll(t, pseudo)
	keep := filepath.Join(pseudo, "keep.txt")
	if err := os.WriteFile(keep, []byte("needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "plain.txt")
	if err := os.WriteFile(plain, []byte("needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, pseudo)

	for _, tc := range []struct {
		name     string
		path     string
		streamed bool
		wantSet  bool
	}{
		{"pseudo-rooted regular file", keep, true, true},
		{"ordinary regular file", plain, false, false},
	} {
		fd, err := unix.Open(tc.path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			t.Fatalf("%s: open: %v", tc.name, err)
		}
		f, err := admitReadFD(fd, tc.path, false, tc.streamed)
		if err != nil {
			t.Fatalf("%s: admit: %v", tc.name, err)
		}
		set := fdNonblocking(t, f)
		_ = f.Close()
		if set != tc.wantSet {
			t.Fatalf("%s: O_NONBLOCK set = %v, want %v", tc.name, set, tc.wantSet)
		}
	}
}

// The sandboxed arm reads a named target under a (stubbed) pseudo root the
// same way: its matches come back, and keeping the nonblocking flag on a real
// disk file changes nothing about what the search finds.
func TestSandboxedGrepReadsAStubbedPseudoRootedRegularFile(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	pseudo := filepath.Join(worktree, "pseudo")
	mkdirAll(t, pseudo)
	keep := filepath.Join(pseudo, "keep.txt")
	if err := os.WriteFile(keep, []byte("needle here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, pseudo)

	got, err := env.Grep(t.Context(), "needle", keep, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if want := "1:needle here"; got != want {
		t.Fatalf("sandboxed named pseudo-rooted regular = %q, want %q", got, want)
	}
}

// Grep on a real never-ending file terminates and reports nothing. /dev/zero
// reads forever while stat reports no size to warn the reader — the shape the
// 4GB-container OOM hit through /proc/kcore (#4480) — so this test only
// finishes because the capped read stops after grepMaxFileBytes and the walk
// skips the file. Naming the device also pins that the /dev skip a walk
// applies never blocks reading a file the caller explicitly targeted.
func TestGrepTerminatesOnADeviceFileNamedAsTheTarget(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", "/dev/zero", "", false, 100, "content")
	if err != nil {
		t.Fatalf("grep /dev/zero: %v", err)
	}
	if got != "" {
		t.Fatalf("grep /dev/zero = %q, want no matches from a zero stream", got)
	}

	got, err = env.Grep(t.Context(), "needle", "/dev/null", "", false, 100, "content")
	if err != nil {
		t.Fatalf("grep /dev/null: %v", err)
	}
	if got != "" {
		t.Fatalf("grep /dev/null = %q, want the empty file's absence of matches", got)
	}
}

// /dev/ptmx is a device named as the search target: admitted, since naming
// a device is a deliberate request, and its read blocks until the slave side
// writes — an idle pty master. The capped read must not outlive its context:
// cancellation has to interrupt the blocked read, where the admitted
// descriptor with O_NONBLOCK cleared sat in read(2) with no deadline and no
// way for the byte cap to act (#4574 round 3, HIGH). Before the fix this
// test's grep goroutine never returns on its own; the watchdog records the
// failure in bounded time and the blocked goroutine is left to the runner.
func TestGrepCancelsABlockedAdmittedStream(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	// On some hosts /dev/ptmx is a symlink. Name the device itself so the
	// search reaches the blocking read even when it ignores symlink entries.
	device, err := filepath.EvalSymlinks("/dev/ptmx")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := env.Grep(ctx, "needle", device, "", false, 100, "content")
		done <- err
	}()
	// No awaitable marks the moment the read blocks, so cancellation rides a
	// tripwire window instead. Either ordering is correct once the read
	// honors the context: cancelled before the open, the search answers at
	// the open; cancelled while blocked, the deadline watcher wakes it.
	select {
	case err := <-done:
		t.Fatalf("the pty-master search returned before cancellation: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	cancel()

	// The read must answer the cancellation promptly, not when a slave
	// writes. The ceiling is a tripwire: the awaitable is the done channel,
	// and only a blocked read can miss it.
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled blocked stream read = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the blocked admitted-stream read did not return within 10s of cancellation")
	}
}

// mkGrepFifoDir lays a real match beside two readerless FIFOs: one a walk
// reaches, one named as a search target. Neither ever gets a writer, so any
// blocking open of either hangs forever — the shape #4574 round 1's HIGH
// finding reproduced under /tmp and /run once a path=/ search took the native
// walk, whose os.DirFS opens block and whose byte cap only applies after a
// successful open.
func mkGrepFifoDir(t *testing.T) (root, walkFifo, namedFifo string) {
	t.Helper()
	root = t.TempDir()
	walkFifo = filepath.Join(root, "pipe")
	namedFifo = filepath.Join(root, "named-pipe")
	writeTestFile(t, filepath.Join(root, "real.txt"), "needle\n")
	for _, fifo := range []string{walkFifo, namedFifo} {
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifo, err)
		}
	}
	return root, walkFifo, namedFifo
}

// A reachable readerless FIFO cannot block a search's completion or its
// cancellation: the walk skips it in the unreadable-file class instead of
// blocking at open until a writer appears, and a cancelled search answers
// with the cancellation rather than waiting behind one. The two searches
// only return because the open is nonblocking and type-checked — before that
// fix this test hung until go test's timeout killed it.
func TestGrepSkipsReaderlessFifosWithoutBlocking(t *testing.T) {
	t.Parallel()
	root, _, namedFifo := mkGrepFifoDir(t)
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", root, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if want := "real.txt"; got != want {
		t.Fatalf("walk past a readerless FIFO = %q, want only %q", got, want)
	}

	got, err = env.Grep(t.Context(), "needle", namedFifo, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("readerless FIFO named as the target = %q, want it skipped without a match", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search over a tree holding a FIFO = %v, want the cancellation itself", err)
	}
}

// The rg routing must not depend on reported size or on #4568's capture bound:
// ripgrep's --max-filesize is metadata-based, so a stream that stats small —
// a FIFO, /proc/kmsg — is searched to its end, and a named target bypasses
// the flag outright. The targets that must never reach rg are a named
// non-regular file, a search rooted inside a pseudo-filesystem root, and a
// file named inside one (the /proc/kmsg class: a deliberate request, bounded
// by the native arm's per-file read cap instead of rg's unbounded read).
// Every case here keeps rg "installed" through the lookPath seam and proves
// the routing with the argv recorder: rg is invoked zero times.
func TestGrepNeverHandsStreamsToRipgrep(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	stream := filepath.Join(root, "stream")
	if err := syscall.Mkfifo(stream, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	mkdirAll(t, filepath.Join(root, "pseudo"))
	writeTestFile(t, filepath.Join(root, "pseudo", "keep.txt"), "needle\n")
	stubPseudoFsRoots(t, filepath.Join(root, "pseudo"))
	rec := &grepArgvRecorder{}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = rec
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }

	// A named FIFO routes native and is refused by the type check without a
	// writer ever appearing.
	got, err := env.Grep(t.Context(), "needle", stream, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("named FIFO = %q, want no matches from a stream entry", got)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("named FIFO went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}

	// A search rooted inside a pseudo root routes native and still searches.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo"), "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.FromSlash("pseudo/keep.txt"); got != want {
		t.Fatalf("pseudo-rooted search = %q, want %q", got, want)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("pseudo-rooted search went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}

	// A file named inside a pseudo root — the /proc/kmsg class — routes
	// native and is still read, bounded by the per-file cap.
	got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pseudo", "keep.txt"), "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if want := "1:needle"; got != want {
		t.Fatalf("file named inside a pseudo root = %q, want %q", got, want)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("file named inside a pseudo root went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}
}

// A symlink alias can spell pseudo-filesystem content as an ordinary path —
// /tmp/proc-alias -> /proc makes /tmp/proc-alias/version stat as a small
// regular file — so the routing classifies what the target resolves to as
// well as how it is spelled (#4574 round 3, MEDIUM). The aliased target
// still gets searched, by the native arm, bounded by its read cap; and a
// directory symlink in a walked tree contributes nothing: fs.WalkDir does
// not descend through one, so the walk cannot reach pseudo content behind
// an alias either.
func TestGrepResolvesPseudoRootAliasesWhenRouting(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	for _, dir := range []string{"pseudo", "plain"} {
		mkdirAll(t, filepath.Join(root, dir))
	}
	writeTestFile(t, filepath.Join(root, "pseudo", "keep.txt"), "needle\n")
	writeTestFile(t, filepath.Join(root, "plain", "keep2.txt"), "needle\n")
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Join(root, "pseudo"), alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "plain"), filepath.Join(root, "plainlink")); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, filepath.Join(root, "pseudo"))

	aliased := filepath.Join(alias, "keep.txt")
	if !grepTakesNativeArm(aliased) {
		t.Fatalf("grepTakesNativeArm(%q) = false, want the resolved pseudo path to route native", aliased)
	}

	rec := &grepArgvRecorder{}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.EnvPolicy = EnvPolicyNone
	env.commandFactory = rec
	env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }

	// Ripgrep is installed and never invoked: the resolved target is
	// pseudo-rooted, and the native arm still reads it through the alias.
	got, err := env.Grep(t.Context(), "needle", aliased, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if rec.argvCalls != 0 {
		t.Fatalf("aliased pseudo target went to ripgrep: argv calls = %d, want 0", rec.argvCalls)
	}
	if want := "1:needle"; got != want {
		t.Fatalf("aliased pseudo target = %q, want %q from the native arm reading through the alias", got, want)
	}

	// A walk over the tree cannot reach pseudo content behind the alias:
	// the stubbed pseudo root is skipped at its real name, and no directory
	// symlink — alias or plainlink — is descended through.
	got, err = env.Grep(t.Context(), "needle", root, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.FromSlash("plain/keep2.txt"); got != want {
		t.Fatalf("walk over symlinked aliases = %q, want only %q", got, want)
	}
}

// The kernel's own /proc behind a symlink, the reviewer's exact fixture.
// Classifying needs no privilege — resolving and stat'ing the alias never
// reads the file, which is what makes kmsg, root-only to read, safe to
// classify.
func TestGrepResolvesAProcAliasWhenRouting(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc exists only on Linux")
	}
	t.Parallel()
	alias := filepath.Join(t.TempDir(), "proc-alias")
	if err := os.Symlink("/proc", alias); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{filepath.Join(alias, "kmsg"), filepath.Join(alias, "version")} {
		if !grepTakesNativeArm(target) {
			t.Errorf("grepTakesNativeArm(%q) = false, want the aliased /proc path to route native", target)
		}
	}
}

// TestSandboxedGrepTimesOutWhenWalkStalls holds the sandboxed native walk
// stalled past the configured grep budget with a live caller context, so the
// search's own bound must stop it. Not parallel: swaps secureBrowseWalkDir.
func TestSandboxedGrepTimesOutWhenWalkStalls(t *testing.T) {
	root := realTempDir(t)
	writeTestFile(t, filepath.Join(root, "match.txt"), "needle\n")

	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = resolvePolicy(t, sandbox.ModeRestricted, filepath.Dir(root), root)
	t.Cleanup(env.Cleanup)
	budget := 25 * time.Millisecond
	env.grepTimeout = &budget

	walk := secureBrowseWalkDir
	t.Cleanup(func() { secureBrowseWalkDir = walk })

	synctest.Test(t, func(t *testing.T) {
		secureBrowseWalkDir = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
			time.Sleep(4 * budget)
			return walk(fsys, name, fn)
		}

		assertWalkTimesOutAndHonorsCancel(t, func(ctx context.Context) error {
			_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
			return err
		})
	})
}

// TestUnsandboxedGrepTimesOutWhenWalkStalls covers both off-sandbox native
// walk routes (grepTakesNativeArm with rg installed, and the rg-absent
// fallback) on a re-rooted child environment, pinning WithWorkingDirectory
// preserving grepTimeout as well. Not parallel: swaps grepWalk and pseudoFsRoots.
func TestUnsandboxedGrepTimesOutWhenWalkStalls(t *testing.T) {
	root := realTempDir(t)
	writeTestFile(t, filepath.Join(root, "match.txt"), "needle\n")

	walk := grepWalk
	t.Cleanup(func() { grepWalk = walk })

	for _, tc := range []struct {
		name       string
		pseudoRoot bool
		hasRg      bool
	}{
		{name: "rg absent fallback"},
		{name: "pseudo-root native route with rg installed", pseudoRoot: true, hasRg: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pseudoRoot {
				stubPseudoFsRoots(t, root)
			}
			parent := NewLocalExecutionEnvironment(filepath.Dir(root))
			if tc.hasRg {
				parent.lookPath = func(string) (string, error) { return "/fixture/rg", nil }
			} else {
				parent.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
			}
			budget := 25 * time.Millisecond
			parent.grepTimeout = &budget
			env := parent.WithWorkingDirectory(root)
			t.Cleanup(env.Cleanup)

			synctest.Test(t, func(t *testing.T) {
				grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
					time.Sleep(4 * budget)
					return walk(fsys, name, fn)
				}

				assertWalkTimesOutAndHonorsCancel(t, func(ctx context.Context) error {
					_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
					return err
				})
			})
		})
	}
}

// TestConfinedGrepTimesOutWhenWalkStalls covers GrepConfinedFiles (backing
// memory_search) under the production confined 10s grep budget. Not parallel:
// swaps secureBrowseWalkDir.
func TestConfinedGrepTimesOutWhenWalkStalls(t *testing.T) {
	env, err := NewConfinedFileEnvironment(realTempDir(t), "memory/personal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Cleanup)
	if _, err := env.WriteFile("notes.md", "needle\n"); err != nil {
		t.Fatal(err)
	}

	walk := secureBrowseWalkDir
	t.Cleanup(func() { secureBrowseWalkDir = walk })

	synctest.Test(t, func(t *testing.T) {
		secureBrowseWalkDir = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
			time.Sleep(11 * time.Second)
			return walk(fsys, name, fn)
		}

		assertWalkTimesOutAndHonorsCancel(t, func(ctx context.Context) error {
			_, err := env.GrepConfinedFiles(ctx, "needle", ".", "", false, 100, "files_with_matches", 0, nil)
			return err
		})
	})
}

// TestRipgrepDisclosureGrepTimesOutWithoutFailingCompletedSearch verifies that
// when ripgrep finishes within the grep budget and a best-effort post-search
// disclosure step (either rg --files oversize counting or the native exclusion
// walk) exceeds the remaining shared budget, Grep preserves its completed
// search result with the timed-out disclosure omitted while caller cancellation
// still returns context.Canceled. Not parallel: swaps grepWalk.
func TestRipgrepDisclosureGrepTimesOutWithoutFailingCompletedSearch(t *testing.T) {
	root := realTempDir(t)
	writeTestFile(t, filepath.Join(root, ".gitignore"), "ignored.txt\n")
	writeTestFile(t, filepath.Join(root, "ignored.txt"), "needle\n")
	matchPath := filepath.Join(root, "match.txt")
	writeTestFile(t, matchPath, "needle\n")
	oversizedPath := filepath.Join(root, "oversized.txt")
	oversizedFile, err := os.Create(oversizedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := oversizedFile.Truncate(int64(grepMaxFileBytes) + 1); err != nil {
		_ = oversizedFile.Close()
		t.Fatal(err)
	}
	if err := oversizedFile.Close(); err != nil {
		t.Fatal(err)
	}

	budget := 25 * time.Millisecond
	stepDelay := 15 * time.Millisecond

	walk := grepWalk
	t.Cleanup(func() { grepWalk = walk })

	for _, tc := range []struct {
		name         string
		exitCode     int
		searchStdout string
		filesDelay   time.Duration
		filesStdout  string
		walkDelay    time.Duration
		wantOut      string
	}{
		{
			name:         "matches preserved when rg --files exceeds remaining budget",
			exitCode:     0,
			searchStdout: matchPath + "\x00",
			filesDelay:   stepDelay,
			filesStdout:  oversizedPath + "\x00",
			wantOut:      "match.txt",
		},
		{
			name:        "empty result preserved when rg --files exceeds remaining budget",
			exitCode:    1,
			filesDelay:  stepDelay,
			filesStdout: oversizedPath + "\x00",
			wantOut:     "",
		},
		{
			name:      "empty result preserved when exclusion walk exceeds remaining budget",
			exitCode:  1,
			walkDelay: stepDelay,
			wantOut:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := NewLocalExecutionEnvironment(root)
			env.EnvPolicy = EnvPolicyNone
			env.lookPath = func(string) (string, error) { return "/fixture/rg", nil }
			env.commandFactory = &scriptedExitRuntime{
				code:         tc.exitCode,
				delay:        stepDelay,
				searchStdout: tc.searchStdout,
				filesDelay:   tc.filesDelay,
				filesStdout:  tc.filesStdout,
			}
			env.grepTimeout = &budget
			t.Cleanup(env.Cleanup)

			synctest.Test(t, func(t *testing.T) {
				grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
					if tc.walkDelay > 0 {
						time.Sleep(tc.walkDelay)
					}
					return walk(fsys, name, fn)
				}

				out, err := env.Grep(context.Background(), "needle", root, "", false, 100, "files_with_matches")
				if err != nil || out != tc.wantOut {
					t.Fatalf("Grep = (%q, %v), want (%q, nil) with timed-out disclosure omitted", out, err, tc.wantOut)
				}

				assertCanceledSearch(t, func(ctx context.Context) error {
					_, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches")
					return err
				})
			})
		})
	}
}

func assertWalkTimesOutAndHonorsCancel(t *testing.T, search func(context.Context) error) {
	t.Helper()
	if err := search(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("search error = %v, want context.DeadlineExceeded", err)
	}
	assertCanceledSearch(t, search)
}

func assertCanceledSearch(t *testing.T, search func(context.Context) error) {
	t.Helper()
	// A canceled caller context still reports context.Canceled, never the
	// internal search deadline.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := search(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("search error = %v, want context.Canceled", err)
	}
}

type scriptedExitError int

func (scriptedExitError) Error() string { return "exit status" }

type scriptedExitRuntime struct {
	scriptedCommandRuntime
	code         int
	delay        time.Duration
	earlyStdout  string
	lateStdout   string
	searchStdout string
	waitErr      error
	filesDelay   time.Duration
	filesStdout  string
	terminated   chan struct{}
	stopOnce     sync.Once
}

func (r *scriptedExitRuntime) Shell(string) commandRuntime {
	return &scriptedExitRuntime{code: r.code, delay: r.delay, terminated: make(chan struct{})}
}

func (r *scriptedExitRuntime) Argv(_ string, args ...string) commandRuntime {
	if slices.Contains(args, "--files") {
		return &scriptedExitRuntime{
			delay:        r.filesDelay,
			searchStdout: r.filesStdout,
			waitErr:      r.waitErr,
			terminated:   make(chan struct{}),
		}
	}
	return &scriptedExitRuntime{
		code:         r.code,
		delay:        r.delay,
		earlyStdout:  r.earlyStdout,
		lateStdout:   r.lateStdout,
		searchStdout: r.searchStdout,
		waitErr:      r.waitErr,
		terminated:   make(chan struct{}),
	}
}

func (r *scriptedExitRuntime) Terminate() {
	r.terminateCalls++
	r.stopOnce.Do(func() { close(r.terminated) })
}

func (r *scriptedExitRuntime) Kill() {
	r.killCalls++
	r.Terminate()
}

func (r *scriptedExitRuntime) Wait() error {
	r.waitCalls++
	if r.earlyStdout != "" && r.config.Stdout != nil {
		_, _ = r.config.Stdout.Write([]byte(r.earlyStdout))
	}
	if r.delay > 0 {
		select {
		case <-time.After(r.delay):
		case <-r.terminated:
			if r.lateStdout != "" && r.config.Stdout != nil {
				_, _ = r.config.Stdout.Write([]byte(r.lateStdout))
			}
			return scriptedExitError(143)
		}
	}
	if r.waitErr != nil {
		return r.waitErr
	}
	if r.searchStdout != "" && r.config.Stdout != nil {
		_, _ = r.config.Stdout.Write([]byte(r.searchStdout))
	}
	if r.code == 0 {
		return nil
	}
	return scriptedExitError(r.code)
}

func (r *scriptedExitRuntime) ExitCode(err error) (int, bool) {
	if code, ok := errors.AsType[scriptedExitError](err); ok {
		return int(code), true
	}
	return 0, false
}
