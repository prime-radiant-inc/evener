//go:build linux || darwin

package execenv

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
)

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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte(tc.aContent), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("needle\n"), 0o644); err != nil {
				t.Fatal(err)
			}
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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(prefix, []byte(bigPath+"\x001:"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payload, bytes.Repeat([]byte("x"), 160<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(suffix, []byte("\n"+shortPath+"\x001:short\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(prefix, []byte(path+"\x001-before\n"+path+"\x002:needle"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payload, bytes.Repeat([]byte("x"), 160<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(suffix, []byte("\n"+path+"\x004:later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(matchPath, []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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
