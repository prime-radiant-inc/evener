//go:build unix

package execenv

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
)

// An ancestor this process cannot stat says nothing about whether a .git is
// there. Reading the stat error as "no .git anywhere" and memoizing it makes
// the environment call the directory non-git for the rest of its life. Only
// ErrNotExist is an absence.
func TestUnreadableAncestorIsNotMemoized(t *testing.T) {
	cases := []struct {
		name    string
		resolve func(env ExecutionEnvironment, dir string) string
	}{
		{
			name: "worktree root resolver",
			resolve: func(env ExecutionEnvironment, dir string) string {
				return GitRootOrEmptyContext(context.Background(), env, dir)
			},
		},
		{
			name:    "main root resolver",
			resolve: ResolveMainRepoRoot,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions, so the stat cannot be made to fail")
			}
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatalf("mkdir repo: %v", err)
			}
			if err := os.Chmod(repo, 0o000); err != nil {
				t.Fatalf("chmod repo: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(repo, 0o755) })
			env := NewLocalExecutionEnvironment(base)

			if got := tc.resolve(env, repo); got != "" {
				t.Fatalf("resolution under an unreadable ancestor = %q, want empty", got)
			}

			if err := os.Chmod(repo, 0o755); err != nil {
				t.Fatalf("restore repo mode: %v", err)
			}
			if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
				t.Fatalf("mkdir .git: %v", err)
			}

			got := tc.resolve(env, repo)
			want, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			if got != want {
				t.Errorf("resolution once the ancestor became readable = %q, want %q: the stat error was memoized as an absence", got, want)
			}
		})
	}
}

// gitPointerStallTripwire bounds the fresh resolution. A regular pointer resolves
// in microseconds, so anything near this is the blocked open the finding names.
const gitPointerStallTripwire = 10 * time.Second

// TestFreshGitRootDoesNotBlockOnAFIFOPointer pins that the FRESH structural
// lookup cannot hang on a .git entry that is not a regular file.
//
// Child construction asks for the root uncached, deliberately: a session
// launched before `git init` must still find the repository a child would see.
// That freshness is what makes the read unsafe — the parent's probe is bounded
// and can give up, but the child's lookup is synchronous and runs before any
// subprocess timeout, so a FIFO at ".git" holds delegate creation open past
// Stop. The capped reader opens non-blocking and admits only a regular file, so
// the pointer answers "unreadable", which the caller records as unresolved
// rather than as the absence of a repository.
func TestFreshGitRootDoesNotBlockOnAFIFOPointer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, ".git")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("named pipes unavailable here: %v", err)
	}

	// A readerless FIFO is the stall: a blocking open of the read end waits for
	// a writer that never comes. Because the resolution carries no context,
	// a failing implementation parks a goroutine for good, so the tripwire
	// attaches a writer to release it and let the binary exit cleanly instead
	// of hanging the whole package after the assertion already failed.
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
		})
	}

	resolved := make(chan struct{})
	go func() {
		_, _ = GitRootOrEmptyFreshDefinitive(NewLocalExecutionEnvironment(dir), dir)
		close(resolved)
	}()
	select {
	case <-resolved:
		release()
	case <-time.After(gitPointerStallTripwire):
		release()
		t.Fatal("the fresh git-root lookup blocked on a FIFO .git entry, which would hold child construction open past Stop")
	}
}

// TestGlobMatchesAStatableUnreadableFile proves boundedDirFS does not hide the
// fs.StatFS fast path os.DirFS provides underneath it. boundedDirFS embeds
// fs.FS as a bare interface value, which exposes only Open, so fs.Stat on a
// boundedDirFS can never find a Stat method and falls back to Open plus
// File.Stat instead of reaching os.DirFS's own Stat the way it would if
// boundedDirFS forwarded it. A file that can be stat'ed but not opened (mode
// 0000) fails that fallback, so it is missed where it used to be found —
// globWalkFS.Stat and cancelFS.Stat both reach the walk's underlying
// filesystem through fs.Stat, so the loss shows up in an ordinary literal-name
// glob. File permissions are meaningless outside Unix, hence the build tag.
func TestGlobMatchesAStatableUnreadableFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const name = "secret.txt"
	path := filepath.Join(root, name)
	writeTestFile(t, path, "x")
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("os.Stat(%q) = %v, want the file to remain stat-able at mode 0000 (else this test proves nothing)", path, err)
	}
	if _, err := os.Open(path); err == nil {
		t.Skip("this user can open a 0000 file; cannot stage a stat-able-but-unreadable file")
	}

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), name, root, true)
	if err != nil {
		t.Fatalf("Glob(%q): %v", name, err)
	}
	want := []string{path}
	if len(matches) != 1 || matches[0] != want[0] {
		t.Fatalf("Glob(%q) = %v, want %v; the stat-able file was not matched because boundedDirFS hides fs.StatFS, so fs.Stat falls back to Open, which a mode-0000 file fails", name, matches, want)
	}
}

// The unsandboxed native grep walk (grepNativeSkipping) and the sandboxed one
// (sandboxFS.grepNative) are two bodies of the same search. This pins that
// they agree on one tree: dot entries, gitignored entries, binary and
// oversized files, symlinks, a named file, a skip predicate and the directory
// entry budget. A difference between them must be a deliberate, named one.

func writeGrepParityTree(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"a.txt":             "needle in a\n",
		"sub/b.txt":         "needle in b\nother\n",
		"sub/deep/c.go":     "package c // needle\n",
		".hidden/d.txt":     "needle hidden\n",
		".dotfile":          "needle dot\n",
		".gitignore":        "ignored/\n*.log\n",
		"ignored/e.txt":     "needle ignored\n",
		"skip.log":          "needle log\n",
		"binary.bin":        "needle\x00bin\n",
		"nomatch.txt":       "nothing here\n",
		"also/needle_f.txt": "needle again\nneedle twice\n",
	}
	for rel, body := range files {
		p := filepath.Join(root, rel)
		mkdirAll(t, filepath.Dir(p))
		writeTestFile(t, p, body)
	}
	if err := os.Mkdir(filepath.Join(root, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Oversize files hold text: a window search skips a NUL-filled sparse hole as
	// binary. Each is written until it passes the read cap in force, so a test
	// that stubs the cap down to fixture size still gets a file both arms stream
	// rather than 16 MiB of search work.
	filler := bytes.Repeat([]byte("filler line\n"), 1<<10)
	for _, big := range []string{"big.txt", "also/big2.txt"} {
		f, err := os.Create(filepath.Join(root, big))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("needle in the head of a huge file\n"); err != nil {
			t.Fatal(err)
		}
		for written := 0; written <= grepMaxFileBytes; written += len(filler) {
			if _, err := f.Write(filler); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func grepErrClass(err error) string {
	if err == nil {
		return "none"
	}
	if _, ok := errors.AsType[*globBudgetError](err); ok {
		return "budget"
	}
	return "other"
}

func TestGrepNativeArmsAgreeOnOneTree(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes swaps the package's read cap, which
	// both arms read. The cap is fixture-sized because the named oversize case
	// searches the whole file: under the production 16 MiB cap, that search
	// spends the sandboxed arm's 30s production grep budget on a loaded runner,
	// and the case fails before either arm disagrees.
	stubGrepMaxFileBytes(t, 64<<10)
	sandboxed, _, root := sandboxedEnv(t, sandbox.ModeReadOnly)
	writeGrepParityTree(t, root)
	plain := NewLocalExecutionEnvironment(root)
	cases := []struct {
		name    string
		path    string
		glob    string
		mode    string
		skip    func(rel string) bool
		budget  int
		wantErr string
		matches bool // the search finds something, so equal outputs are not both empty
	}{
		{name: "content from the root", matches: true, path: ".", mode: "content"},
		{name: "files with matches", matches: true, path: ".", mode: "files_with_matches"},
		{name: "count", matches: true, path: ".", mode: "count"},
		{name: "glob filter", matches: true, path: ".", glob: "*.go", mode: "content"},
		// #6201's adopted -g override must hold on both native arms: the
		// filter names the dotfile, so it is searched.
		{name: "glob filter selects a hidden file", matches: true, path: ".", glob: ".dotfile", mode: "files_with_matches"},
		{name: "subdirectory", matches: true, path: "sub", mode: "content"},
		{name: "directory with only an oversize file and a match", path: "also", mode: "content"},
		{name: "skip predicate", path: ".", mode: "files_with_matches", skip: func(rel string) bool { return rel == "a.txt" }},
		{name: "named file", matches: true, path: "a.txt", mode: "content"},
		{name: "named file, count", matches: true, path: "a.txt", mode: "count"},
		{name: "named file with a glob that excludes it", path: "a.txt", glob: "*.go", mode: "content"},
		{name: "named file the skip predicate names", path: "a.txt", mode: "content", skip: func(rel string) bool { return true }},
		{name: "named dotfile", path: ".dotfile", mode: "content"},
		// #6201's -g override on a named dotfile: the filter names it, so
		// both arms surface it (the sandboxed named-file path has its own
		// dotfile default, pinned here against regressing separately).
		{name: "named dotfile with a glob that names it", matches: true, path: ".dotfile", glob: ".dotfile", mode: "content"},
		{name: "named gitignored file", matches: true, path: "ignored/e.txt", mode: "content"},
		{name: "named gitignored by pattern", matches: true, path: "skip.log", mode: "content"},
		{name: "named binary file", path: "binary.bin", mode: "content"},
		{name: "named oversize file", matches: true, path: "big.txt", mode: "content"},
		{name: "named hidden directory", path: ".hidden", mode: "content"},
		{name: "directory entry budget", path: ".", mode: "content", budget: 3, wantErr: "budget"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.budget > 0 {
				stubMaxGlobDirEntries(t, tc.budget)
			} else {
				t.Parallel()
			}
			target := filepath.Join(root, tc.path)

			wantOut, wantErr := plain.grepNativeSkipping(context.Background(), "needle", target, tc.glob, false, 100, tc.mode, 0, tc.skip)
			var gotOut string
			var gotErr error
			if tc.skip != nil {
				gotOut, gotErr = sandboxed.GrepConfinedFiles(context.Background(), "needle", target, tc.glob, false, 100, tc.mode, 0, tc.skip)
			} else {
				gotOut, gotErr = sandboxed.Grep(context.Background(), "needle", target, tc.glob, false, 100, tc.mode)
			}
			if want := cmp.Or(tc.wantErr, "none"); grepErrClass(wantErr) != want {
				t.Fatalf("unsandboxed err class = %s (%v), want %s", grepErrClass(wantErr), wantErr, want)
			}
			if grepErrClass(gotErr) != grepErrClass(wantErr) {
				t.Fatalf("sandboxed err = %v, unsandboxed err = %v", gotErr, wantErr)
			}
			if tc.matches && wantOut == "" {
				t.Fatal("unsandboxed search found nothing")
			}
			if gotOut != wantOut {
				t.Fatalf("sandboxed output differs from unsandboxed:\nsandboxed:\n%s\nunsandboxed:\n%s", gotOut, wantOut)
			}
		})
	}
}

// The arms differ on purpose in three places, all because the sandboxed walk
// opens beneath a policy-checked root without following links: a symlink
// named as the target is refused rather than followed, a symlinked file inside
// a searched directory is left out of the walk, and a missing target is an
// error rather than an empty result.
func TestGrepNativeArmsDifferOnSymlinksAndMissingTargets(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes swaps the package's read cap, which
	// both arms read.
	stubGrepMaxFileBytes(t, 64<<10)
	sandboxed, _, root := sandboxedEnv(t, sandbox.ModeReadOnly)
	writeGrepParityTree(t, root)
	if err := os.Symlink("a.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	plain := NewLocalExecutionEnvironment(root)
	ctx := context.Background()
	search := func(path string) (plainOut string, plainErr error, sandboxedOut string, sandboxedErr error) {
		target := filepath.Join(root, path)
		plainOut, plainErr = plain.grepNativeSkipping(ctx, "needle", target, "", false, 100, "files_with_matches", 0, nil)
		sandboxedOut, sandboxedErr = sandboxed.Grep(ctx, "needle", target, "", false, 100, "files_with_matches")
		return
	}

	for _, named := range []string{"link.txt", "linkdir"} {
		_, plainErr, _, sandboxedErr := search(named)
		if plainErr != nil {
			t.Fatalf("unsandboxed search of symlink %s: %v", named, plainErr)
		}
		if _, denied := errors.AsType[*sandbox.DeniedError](sandboxedErr); !denied {
			t.Fatalf("sandboxed search of symlink %s: %v, want a typed denial", named, sandboxedErr)
		}
	}

	plainOut, plainErr, sandboxedOut, sandboxedErr := search(".")
	if plainErr != nil || sandboxedErr != nil {
		t.Fatalf("walk errors: unsandboxed %v, sandboxed %v", plainErr, sandboxedErr)
	}
	hasLink := func(out string) bool { return strings.Contains(out, "link.txt") }
	if !hasLink(plainOut) || hasLink(sandboxedOut) {
		t.Fatalf("symlinked file in a walk: unsandboxed found=%t, sandboxed found=%t, want true and false", hasLink(plainOut), hasLink(sandboxedOut))
	}

	plainOut, plainErr, _, sandboxedErr = search("missing.txt")
	if plainErr != nil || plainOut != "" {
		t.Fatalf("unsandboxed search of a missing path = %q, %v, want an empty result", plainOut, plainErr)
	}
	if sandboxedErr == nil {
		t.Fatal("sandboxed search of a missing path succeeded, want an error")
	}
}

// A regular file under a pseudo root is the kmsg shape: it reports itself
// regular, its stat means nothing, and without O_NONBLOCK its read can block
// in read(2) where neither cancellation nor a deadline can reach it (#4574
// round 4, HIGH). The admitting open keeps the flag for a regular file whose
// resolved path sits inside a pseudo root — one reached through a walk root
// inside the pseudo tree, or through a leaf symlink that aliases into it —
// so the runtime poller owns the descriptor and the capped read's deadline
// can interrupt the stream. An ordinary regular file still gets the ordinary
// blocking descriptor, and keeping the flag on a real disk file must not
// change what a search of it finds.
func TestGrepAdmitKeepsPseudoRootedRegularsNonblocking(t *testing.T) {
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
	if err := os.Symlink(keep, filepath.Join(root, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, pseudo)

	for _, tc := range []struct {
		name    string
		fsys    grepAdmitFS
		open    string
		wantSet bool
	}{
		{
			name:    "named target inside a pseudo root",
			fsys:    grepAdmitFS{FS: os.DirFS(pseudo), root: pseudo, ctx: t.Context(), rootPseudo: grepRootIsPseudo(pseudo)},
			open:    "keep.txt",
			wantSet: true,
		},
		{
			name:    "symlink leaf into a pseudo root",
			fsys:    grepAdmitFS{FS: os.DirFS(root), root: root, ctx: t.Context()},
			open:    "alias.txt",
			wantSet: true,
		},
		{
			name:    "ordinary regular file",
			fsys:    grepAdmitFS{FS: os.DirFS(root), root: root, ctx: t.Context()},
			open:    "plain.txt",
			wantSet: false,
		},
	} {
		f, err := tc.fsys.Open(tc.open)
		if err != nil {
			t.Fatalf("%s: open: %v", tc.name, err)
		}
		cf, ok := f.(*grepCtxFile)
		if !ok {
			_ = f.Close()
			t.Fatalf("%s: open returned %T, want *grepCtxFile", tc.name, f)
		}
		set := fdNonblocking(t, cf.File)
		_ = cf.Close()
		if set != tc.wantSet {
			t.Fatalf("%s: O_NONBLOCK set = %v, want %v", tc.name, set, tc.wantSet)
		}
	}
}

// Keeping O_NONBLOCK on a regular file must not change what a search of it
// finds: a named target under a (stubbed) pseudo root still reads back its
// matches through the full grep path, on the off arm as on the sandboxed one.
func TestGrepReadsAStubbedPseudoRootedRegularFile(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	pseudo := filepath.Join(root, "pseudo")
	mkdirAll(t, pseudo)
	keep := filepath.Join(pseudo, "keep.txt")
	if err := os.WriteFile(keep, []byte("needle here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, pseudo)

	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", keep, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if want := "1:needle here"; got != want {
		t.Fatalf("named pseudo-rooted regular = %q, want %q", got, want)
	}
}

// Unix-gated regressions for the list_dir walk's root open, round 4 of the
// #2375 budget work: the off-sandbox walk opens the requested path itself, so
// a readerless FIFO as the target must fail the open promptly instead of
// blocking it until a writer appears, an already-cancelled context must be
// answered before any open, and a symlink to a directory must keep
// traversing. The sandboxed arm opens through openat with O_DIRECTORY already,
// so its FIFO parity is pinned here too.

// mkListDirFIFO makes a readerless named pipe at dir/pipe and returns its
// path. No writer is ever opened for it, so an unfenced open for reading
// blocks at the open itself.
func mkListDirFIFO(t *testing.T, dir string) string {
	t.Helper()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	return fifo
}

// TestListDirBudgetDoesNotBlockOnAReaderlessFIFO is round 4's medium: opening
// a FIFO for reading blocks at the open until a writer appears, and the walk's
// root open had no fence in front of it — the cancellation-aware chunked
// reader behind the open was never reached, so a list_dir on a FIFO target
// hung past any context's help. The open must fail a FIFO promptly in the
// not-a-directory class, naming the requested path.
func TestListDirBudgetDoesNotBlockOnAReaderlessFIFO(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	fifo := mkListDirFIFO(t, dir)

	type listing struct {
		entries []DirEntry
		err     error
	}
	done := make(chan listing, 1)
	go func() {
		entries, err := env.ListDirectoryWithBudget(t.Context(), fifo, 1, NewDirListBudget(0, 1000, 0))
		done <- listing{entries, err}
	}()
	select {
	case got := <-done:
		if got.err == nil {
			t.Fatalf("listing a FIFO target succeeded: %v", got.entries)
		}
		if !errors.Is(got.err, syscall.ENOTDIR) {
			t.Fatalf("FIFO target = %q, want the not-a-directory class (ENOTDIR), not a block", got.err)
		}
		var perr *fs.PathError
		if !errors.As(got.err, &perr) || perr.Path != fifo {
			t.Fatalf("FIFO target error = %q, want a *fs.PathError naming the requested path %q", got.err, fifo)
		}
	case <-time.After(5 * time.Second):
		t.Error("list_dir on a readerless FIFO blocked past 5s: the root open must be directory-fenced so a FIFO fails ENOTDIR promptly, not wait for a writer")
	}
}

// TestListDirBudgetAnswersACancelledContextBeforeTheOpen pins the context
// half of the medium: cancellation must be checked before the root open, not
// only between the chunks of a listing that already started — with a FIFO at
// the requested path there is no such listing to cancel, so a walk that only
// checked ctx inside the reader would still block at the open. An
// already-cancelled call must answer context.Canceled promptly without
// opening anything.
func TestListDirBudgetAnswersACancelledContextBeforeTheOpen(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	fifo := mkListDirFIFO(t, dir)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := env.ListDirectoryWithBudget(ctx, fifo, 1, NewDirListBudget(0, 1000, 0))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled list_dir over a FIFO root = %q, want context.Canceled answered before any open", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a cancelled list_dir blocked on a FIFO root: ctx must be checked before the open, where no chunked read can ever land the cancellation")
	}
}

// TestSandboxedListDirBudgetAnswersACancelledContextBeforeTheOpen is the
// confined twin of TestListDirBudgetAnswersACancelledContextBeforeTheOpen:
// the root open resolves the requested path component by component and is
// the arm's one filesystem touch before the walk's own checks — a resolution
// over an unavailable mount is exactly the unbounded wait the budget exists
// to prevent — so an already-cancelled call must answer before it. The
// missing target proves the point: a walk that opened would answer the
// filesystem's ENOENT, and only a walk that never touched the filesystem
// answers the cancellation.
func TestSandboxedListDirBudgetAnswersACancelledContextBeforeTheOpen(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	missing := filepath.Join(worktree, "definitely-not-here-xyz")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	entries, err := env.ListDirectoryWithBudget(ctx, missing, 1, NewDirListBudget(0, 1000, 0))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled confined list_dir = (%v, %q), want context.Canceled answered before the root open", entries, err)
	}
}

// TestSandboxedListDirBudgetKeepsSandboxDenialsUnwrapped pins the round-5
// redaction finding: a typed sandbox denial is its own disclosure contract —
// Error() reduces the requested path to a basename, and a sensitive denial
// omits the path entirely — so the root-open wrap must return it unchanged:
// the fs.PathError shell prints the FULL requested path around whatever the
// denial chose to disclose, which for the sensitive denials darwin's
// canonical-path recheck can produce is exactly the leak the masking policy
// exists to prevent. The Linux-reachable denial here is the symlink
// component refusal, whose own diagnostic deliberately names the offending
// component and its target — disclosure chosen by the denial, not by the
// wrap — so the pinned property is the shell's absence, which holds for
// every typed denial on both arms.
func TestSandboxedListDirBudgetKeepsSandboxDenialsUnwrapped(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	link := filepath.Join(worktree, "link")
	if err := os.Symlink(worktree, link); err != nil {
		t.Fatal(err)
	}

	_, err := env.ListDirectoryWithBudget(t.Context(), link, 1, NewDirListBudget(0, 1000, 0))
	if _, ok := errors.AsType[*sandbox.DeniedError](err); !ok {
		t.Fatalf("a symlink root must refuse through the typed sandbox denial, got %q", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Fatalf("the typed denial must return unchanged: the fs.PathError shell prints the full requested path %q around the denial's own disclosure contract: %q", link, err)
	}
}

// TestListDirBudgetListsThroughASymlinkToADirectory pins the fence's edge:
// O_DIRECTORY constrains the target's type after the link resolves, so a
// symlink pointing at a directory must keep traversing exactly as the legacy
// walk's followed open did — same entries, same names.
func TestListDirBudgetListsThroughASymlinkToADirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	mkdirAll(t, target)
	writeTestFile(t, filepath.Join(target, "leaf.txt"), "x")
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(root)

	legacy, err := env.ListDirectory(link, 2)
	if err != nil {
		t.Fatalf("legacy walk through a symlinked root: %v", err)
	}
	got, err := env.ListDirectoryWithBudget(t.Context(), link, 2, NewDirListBudget(0, 1000, 0))
	if err != nil {
		t.Fatalf("budgeted walk through a symlinked root: %v", err)
	}
	if !slices.Equal(got, legacy) || len(got) != 1 || got[0].Name != "leaf.txt" {
		t.Fatalf("budgeted walk through a symlinked root = %v, want exactly the legacy listing %v", got, legacy)
	}
}

// TestSandboxedListDirBudgetRejectsAFIFOTargetPromptly pins the confined
// arm's side of the round-4 medium: its root open is an openat with
// O_DIRECTORY, so a FIFO target has always failed promptly there. Prompt
// completion is the contract and holds on every platform; the CLASS of the
// refusal is the resolver's to choose — Linux's openat2 surfaces the raw
// ENOTDIR, while darwin's component walk classifies a non-directory final
// component as a traversal refusal (sandbox.ErrSymlinkComponent), which mapOpenErr
// answers with the typed symlink denial, a refusal that does not preserve
// ENOTDIR. Both are prompt, structured refusals of the same target.
func TestSandboxedListDirBudgetRejectsAFIFOTargetPromptly(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	fifo := mkListDirFIFO(t, worktree)

	done := make(chan error, 1)
	go func() {
		_, err := env.ListDirectoryWithBudget(t.Context(), fifo, 1, NewDirListBudget(0, 1000, 0))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("confined listing of a FIFO target succeeded")
		}
		if runtime.GOOS == "darwin" {
			if _, ok := errors.AsType[*sandbox.DeniedError](err); !ok {
				t.Fatalf("confined FIFO target on darwin = %q, want the resolver's typed symlink denial", err)
			}
		} else if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("confined FIFO target = %q, want the not-a-directory class (ENOTDIR)", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("confined list_dir blocked on a FIFO root: the openat with O_DIRECTORY must fail a FIFO promptly")
	}
}

// The off-sandbox walks (legacy and budgeted) and the sandboxed walks (legacy
// and budgeted) each assemble a DirEntry. They must agree field for field on
// every kind of entry, since the list_dir tool renders the same row from any of
// them.
func TestListDirectoryEntriesAgreeAcrossWalks(t *testing.T) {
	sandboxed, _, root := sandboxedEnv(t, sandbox.ModeReadOnly)
	for rel, mode := range map[string]os.FileMode{"plain.txt": 0o644, "run.sh": 0o755, "sub/inner.txt": 0o600, "sub/deeper/leaf": 0o755} {
		p := filepath.Join(root, rel)
		mkdirAll(t, filepath.Dir(p))
		if err := os.WriteFile(p, []byte("content of "+rel), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("plain.txt", filepath.Join(root, "link-to-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(root, "link-to-dir")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := NewLocalExecutionEnvironment(root)

	want, err := plain.ListDirectory(root, 3)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]DirEntry{}
	for _, e := range want {
		kinds[e.Name] = e
	}
	// The fixture must exercise each kind, or equal output proves nothing.
	if e := kinds["run.sh"]; !e.IsExec || !e.IsRegular || e.Size == 0 {
		t.Fatalf("executable entry = %+v", e)
	}
	if e := kinds["link-to-file"]; !e.IsSymlink || e.IsRegular {
		t.Fatalf("symlink entry = %+v", e)
	}
	if e := kinds["pipe"]; e.IsRegular || e.IsDir {
		t.Fatalf("fifo entry = %+v", e)
	}
	if e := kinds["sub"]; !e.IsDir {
		t.Fatalf("directory entry = %+v", e)
	}

	budgeted := func(env *LocalExecutionEnvironment) []DirEntry {
		t.Helper()
		got, err := env.ListDirectoryWithBudget(t.Context(), root, 3, NewDirListBudget(0, 1000, 0))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	legacySandboxed, err := sandboxed.ListDirectory(root, 3)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]DirEntry{
		"unsandboxed budgeted": budgeted(plain),
		"sandboxed legacy":     legacySandboxed,
		"sandboxed budgeted":   budgeted(sandboxed),
	} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s walk differs from the unsandboxed legacy walk:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

// TestOpenRegularBeneathRoot_RefusesSymlinkedIntermediateDir (FU3 round 13, M2)
// asserts OpenRegularBeneathRoot refuses a symlink at an intermediate directory
// component, not just at the leaf. OpenRegularNoFollow only protects the final
// component with O_NOFOLLOW; intermediate dirs are protected only by the
// filecheck.SymlinkErrorDeep pre-walk (Lstat before open), which leaves a TOCTOU window.
// OpenRegularBeneathRoot walks every component via openat(O_NOFOLLOW), so a
// symlinked intermediate is refused atomically (ELOOP) without following it.
//
// This test calls OpenRegularBeneathRoot directly with a symlinked parent
// component, bypassing any pre-walk — proving the descriptor-relative walk
// itself catches the symlink, not the pre-walk.
func TestOpenRegularBeneathRoot_RefusesSymlinkedIntermediateDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// Create a real sessions/ dir with a real file inside.
	realSessions := filepath.Join(root, "realSessions")
	mkdirAll(t, realSessions)
	realFile := filepath.Join(realSessions, "transcript.jsonl")
	writeTestFile(t, realFile, `{"kind":"header"}`+"\n")

	// Replace sessions/ with a symlink to the real sessions dir.
	if err := os.Symlink(realSessions, filepath.Join(root, "sessions")); err != nil {
		t.Fatal(err)
	}

	// The path through the symlinked sessions/ dir.
	symlinkedPath := filepath.Join(root, "sessions", "transcript.jsonl")

	// OpenRegularBeneathRoot must refuse: sessions/ is a symlink.
	f, err := OpenRegularBeneathRoot(symlinkedPath, root)
	if f != nil {
		_ = f.Close()
		t.Fatal("OpenRegularBeneathRoot followed a symlinked intermediate dir; should refuse")
	}
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got: %v", err)
	}
}

// TestOpenRegularBeneathRoot_RefusesSymlinkedRoot asserts the walk's anchor
// itself is no-followed: the root open carries O_NOFOLLOW, so a root whose own
// final component is a symlink is refused (ELOOP) rather than followed. This is
// what lets a caller anchor at an intermediate directory such as projects/
// without reopening the intermediate-component TOCTOU window. Ancestors above
// the root stay followable by design; only the root's final component is
// guarded.
func TestOpenRegularBeneathRoot_RefusesSymlinkedRoot(t *testing.T) {
	t.Parallel()
	realRoot := t.TempDir()
	mkdirAll(t, filepath.Join(realRoot, "sessions"))
	writeTestFile(t, filepath.Join(realRoot, "sessions", "transcript.jsonl"), "payload")

	// The root path itself is a symlink to the real root.
	symlinkRoot := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path := filepath.Join(symlinkRoot, "sessions", "transcript.jsonl")

	f, err := OpenRegularBeneathRoot(path, symlinkRoot)
	if f != nil {
		_ = f.Close()
		t.Fatal("OpenRegularBeneathRoot followed a symlinked root; should refuse")
	}
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlinked-root refusal, got: %v", err)
	}
}

// TestOpenRegularBeneathRoot_AllowsDotDotPrefixedComponent asserts the escape
// guard is component-aware: a path whose first component merely begins with
// ".." (a legitimate bucket name such as "..hidden") is still beneath root and
// must open, not be rejected as an escape. The local job sweep deliberately
// admits legacy- and foreign-named buckets, so such a name must stay readable.
func TestOpenRegularBeneathRoot_AllowsDotDotPrefixedComponent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "..hidden"))
	path := filepath.Join(root, "..hidden", "transcript.jsonl")
	writeTestFile(t, path, "payload")

	f, err := OpenRegularBeneathRoot(path, root)
	if err != nil {
		t.Fatalf("OpenRegularBeneathRoot refused a ..-prefixed component: %v", err)
	}
	defer f.Close()
	got := make([]byte, len("payload"))
	if _, err := f.Read(got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("read = %q, want payload", got)
	}
}

// TestOpenRegularBeneathRoot_RefusesEscapingPath asserts the component-aware
// guard still refuses a path that genuinely escapes root.
func TestOpenRegularBeneathRoot_RefusesEscapingPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "evil.jsonl")
	writeTestFile(t, outside, "payload")

	f, err := OpenRegularBeneathRoot(filepath.Join(root, "..", filepath.Base(outside)), root)
	if f != nil {
		_ = f.Close()
		t.Fatal("OpenRegularBeneathRoot opened a path escaping root")
	}
	if err == nil || !strings.Contains(err.Error(), "escapes root") {
		t.Fatalf("expected escapes-root refusal, got: %v", err)
	}
}

// TestOpenRegularBeneathRoot_RefusesSymlinkedLeaf asserts the leaf-level
// O_NOFOLLOW guarantee also holds when root is provided.
func TestOpenRegularBeneathRoot_RefusesSymlinkedLeaf(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// Create sessions/ dir with a real file outside the leaf path.
	mkdirAll(t, filepath.Join(root, "sessions"))
	realFile := filepath.Join(root, "real.jsonl")
	writeTestFile(t, realFile, `{"kind":"header"}`+"\n")

	// Symlink the leaf.
	leafPath := filepath.Join(root, "sessions", "transcript.jsonl")
	if err := os.Symlink(realFile, leafPath); err != nil {
		t.Fatal(err)
	}

	f, err := OpenRegularBeneathRoot(leafPath, root)
	if f != nil {
		_ = f.Close()
		t.Fatal("OpenRegularBeneathRoot followed a symlinked leaf; should refuse")
	}
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got: %v", err)
	}
}

// TestOpenRegularBeneathRoot_OpensRegularFile asserts the happy path: a
// regular file beneath root opens and reads back its bytes.
func TestOpenRegularBeneathRoot_OpensRegularFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "sessions"))
	path := filepath.Join(root, "sessions", "transcript.jsonl")
	writeTestFile(t, path, "payload")

	f, err := OpenRegularBeneathRoot(path, root)
	if err != nil {
		t.Fatalf("OpenRegularBeneathRoot: %v", err)
	}
	defer f.Close()
	got := make([]byte, len("payload"))
	if _, err := f.Read(got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("read = %q, want payload", got)
	}
}

// openBeneathRootOrFailFast runs OpenRegularBeneathRoot and returns its result,
// failing the test (with a clear message) if it does not return within a few
// seconds. This guards the suite against an unbounded hang: openat(O_RDONLY) on
// a FIFO at an intermediate component blocks indefinitely waiting for a writer,
// so a regression that drops O_NONBLOCK from the intermediate openat surfaces
// as a visible timeout rather than a stuck suite.
func openBeneathRootOrFailFast(t *testing.T, path, root string) (*os.File, error) {
	t.Helper()
	type result struct {
		f   *os.File
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		f, err := OpenRegularBeneathRoot(path, root)
		resCh <- result{f, err}
	}()
	select {
	case res := <-resCh:
		return res.f, res.err
	case <-time.After(5 * time.Second):
		t.Fatalf("OpenRegularBeneathRoot hung on %q beneath %q (an intermediate openat blocked, likely a FIFO without O_NONBLOCK)", path, root)
		return nil, nil // unreachable
	}
}

// TestOpenRegularBeneathRoot_RefusesFIFOIntermediate (FU3 round 14, M-FIFO)
// asserts the descriptor walk opens every intermediate component with
// O_NONBLOCK so a FIFO planted at an intermediate directory component fails
// fast instead of hanging the read. openat(O_RDONLY) on a FIFO blocks
// indefinitely waiting for a writer, so without O_NONBLOCK the fstat "is it a
// directory?" check never runs and the whole read hangs — a regression of the
// pre-fix full-path open, which rejected a FIFO intermediate immediately
// (ENOTDIR during path resolution). Post-fix the FIFO opens nonblocking and
// fstat rejects it as "not a directory" promptly. The goroutine +
// select-timeout makes a regression fail as a visible timeout instead of
// hanging the suite.
func TestOpenRegularBeneathRoot_RefusesFIFOIntermediate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dirs []string
	}{
		{"top-level", nil},
		{"nested", []string{"level1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			parent := filepath.Join(append([]string{root}, tc.dirs...)...)
			mkdirAll(t, parent)
			if err := unix.Mkfifo(filepath.Join(parent, "sessions"), 0o644); err != nil {
				t.Fatal(err)
			}
			f, err := openBeneathRootOrFailFast(t, filepath.Join(parent, "sessions", "transcript.jsonl"), root)
			if f != nil {
				_ = f.Close()
				t.Fatal("returned a file through a FIFO intermediate")
			}
			if err == nil || !strings.Contains(err.Error(), "not a directory") {
				t.Fatalf("got %v, want prompt not-a-directory error", err)
			}
		})
	}
}

// fdNonblocking reports whether f's descriptor still carries O_NONBLOCK,
// read through SyscallConn so the runtime's own view of the descriptor
// never changes what the flag register says.
func fdNonblocking(t *testing.T, f *os.File) bool {
	t.Helper()
	conn, err := f.SyscallConn()
	if err != nil {
		t.Fatalf("syscall conn: %v", err)
	}
	set := false
	if cerr := conn.Control(func(fd uintptr) {
		flags, ferr := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if ferr != nil {
			t.Errorf("F_GETFL: %v", ferr)
			return
		}
		set = flags&unix.O_NONBLOCK != 0
	}); cerr != nil {
		t.Fatalf("control: %v", cerr)
	}
	return set
}

// OpenRegularNoFollow is the dedupe-read primitive for content-addressed
// storage: one descriptor, validated before any read.

// TestOpenRegularNoFollowRefusesSymlinkAtLeaf pins the primary guarantee: a
// symlink at the leaf is refused without its target ever being opened, even
// when the target holds the same bytes a dedupe compare would accept.
func TestOpenRegularNoFollowRefusesSymlinkAtLeaf(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target.bin")
	if err := os.WriteFile(target, []byte("payload"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "link.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	f, err := OpenRegularNoFollow(link)
	if f != nil {
		_ = f.Close()
		t.Fatal("OpenRegularNoFollow returned a file for a symlinked leaf")
	}
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("OpenRegularNoFollow(symlink) err = %v, want a symlink refusal", err)
	}
}

// TestOpenRegularNoFollowRefusesNonRegularWithoutBlocking pins the FIFO
// hazard: the open must never block on a read-only FIFO, and the entry must
// be refused rather than read.
func TestOpenRegularNoFollowRefusesNonRegularWithoutBlocking(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	f, err := OpenRegularNoFollow(fifo)
	if f != nil {
		_ = f.Close()
		t.Fatal("OpenRegularNoFollow returned a file for a FIFO")
	}
	if err == nil || !strings.Contains(err.Error(), "regular") {
		t.Fatalf("OpenRegularNoFollow(fifo) err = %v, want a not-regular refusal", err)
	}
}

// TestOpenRegularNoFollowOpensRegularFile pins the happy path: a regular
// file opens and reads back its exact bytes.
func TestOpenRegularNoFollowOpensRegularFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "file.bin")
	if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	f, err := OpenRegularNoFollow(path)
	if err != nil {
		t.Fatalf("OpenRegularNoFollow(regular): %v", err)
	}
	defer f.Close()
	got := make([]byte, len("payload"))
	if _, err := f.Read(got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("read bytes = %q, want payload", got)
	}
}

// openRegularFollow's streamed flag is the /proc/kmsg guard: a regular file
// whose path names pseudo-filesystem content is a stream — it reports itself
// regular, its stat means nothing, and its read can block in read(2) where
// neither cancellation nor a read deadline can reach it (#4574 round 4,
// HIGH). Such a file keeps O_NONBLOCK so the runtime poller owns the
// descriptor and the deadline can interrupt it; an ordinary regular file
// still gets the ordinary blocking descriptor back, since a disk read never
// blocks past its data.
func TestOpenRegularFollowKeepsNonblockingForStreamedRegulars(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		streamed bool
		wantSet  bool
	}{
		{"ordinary regular file", false, false},
		{"pseudo-rooted regular file", true, true},
	} {
		f, err := openRegularFollow(path, false, tc.streamed)
		if err != nil {
			t.Fatalf("%s: open: %v", tc.name, err)
		}
		set := fdNonblocking(t, f)
		_ = f.Close()
		if set != tc.wantSet {
			t.Fatalf("%s: O_NONBLOCK set = %v, want %v", tc.name, set, tc.wantSet)
		}
	}
}

// The off (not fd-anchored) arm of the file tools reads through the injected
// afero filesystem, so its reads need the admission the sandboxed arm's
// admitReadFD already enforces: a FIFO is refused before the open can block on
// a writer, a device is refused rather than read, and an oversized regular
// file fails at the byte cap instead of loading whole (issue #4556).

// offArmReadOrFailFast runs read, failing the test when it does not return
// within seconds, so a regression that opens a FIFO with a blocking open
// surfaces as a visible timeout instead of a stuck suite (the same tripwire
// shape as readFileOrFailFast on the sandboxed arm).
func offArmReadOrFailFast(t *testing.T, read func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- read() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("read did not return (a FIFO was opened without O_NONBLOCK)")
		return nil // unreachable
	}
}

// Off-arm ReadFile refuses FIFOs (without blocking) and device files.
func TestReadFileOffArmRefusesNonRegular(t *testing.T) {
	t.Parallel()
	t.Run("fifo", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifo := filepath.Join(dir, "pipe")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		err := offArmReadOrFailFast(t, func() error {
			_, err := NewLocalExecutionEnvironment(dir).ReadFile(fifo, nil, nil)
			return err
		})
		if !errors.Is(err, errNotRegularFile) {
			t.Fatalf("ReadFile(FIFO) = %v, want errNotRegularFile", err)
		}
	})
	t.Run("device", func(t *testing.T) {
		t.Parallel()
		if _, err := NewLocalExecutionEnvironment(t.TempDir()).ReadFile(os.DevNull, nil, nil); !errors.Is(err, errNotRegularFile) {
			t.Fatalf("ReadFile(%s) = %v, want errNotRegularFile", os.DevNull, err)
		}
	})
}

// TestReadFileOffArmCapsWholeFileRead pins the off arm's byte cap: a regular
// file past MaxWholeFileReadBytes fails with the limit refusal instead of
// loading whole — the OOM of issue #4556. The fixture is sparse, so reaching
// the refusal costs no I/O.
func TestReadFileOffArmCapsWholeFileRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	path := filepath.Join(dir, "oversize.log")
	sparseOversize(t, path)
	_, raw, _, err := env.ReadFileRichAndBytesCtx(context.Background(), path, nil, nil)
	if err == nil {
		t.Fatalf("ReadFileRichAndBytesCtx(oversize) = %d bytes, nil; want the read-limit refusal", len(raw))
	}
	rle, capped := errors.AsType[*ReadLimitError](err)
	if !capped {
		t.Fatalf("ReadFileRichAndBytesCtx(oversize) err = %v, want a *ReadLimitError", err)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
	if raw != nil {
		t.Fatalf("ReadFileRichAndBytesCtx(oversize) returned %d bytes alongside the refusal", len(raw))
	}
}

// TestEditFileOffArmRefusesFIFOWithoutBlocking pins edit_file's read: an edit
// loads the whole target before matching, so a FIFO target must be refused at
// that read rather than blocking on it.
func TestEditFileOffArmRefusesFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	err := offArmReadOrFailFast(t, func() error {
		_, err := env.EditFile(fifo, "old", "new", false)
		return err
	})
	if !errors.Is(err, errNotRegularFile) {
		t.Fatalf("EditFile(FIFO) err = %v, want the not-regular refusal", err)
	}
}

// TestReadFileRawOffArmRefusesFIFOWithoutBlocking pins apply_patch's read
// seam: ReadFileRaw feeds every file a patch names, so its off arm must refuse
// a FIFO rather than blocking on it.
func TestReadFileRawOffArmRefusesFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	err := offArmReadOrFailFast(t, func() error {
		_, err := env.ReadFileRaw(fifo)
		return err
	})
	if !errors.Is(err, errNotRegularFile) {
		t.Fatalf("ReadFileRaw(FIFO) err = %v, want the not-regular refusal", err)
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestReadFileOffArmRefusesOversizeBeforeReadingIt pins the off arm's refusal
// BEFORE any ingest: the fixture is dense NUL-free bytes past the cap, so a
// regression that reads first would both stream content past the cap and
// allocate for it, where the sparse fixtures cannot tell refusal-before-read
// from read-then-refuse (issue #4556).
func TestReadFileOffArmRefusesOversizeBeforeReadingIt(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	path := filepath.Join(env.WorkingDirectory(), "oversize-dense.log")
	writeDenseOversize(t, path)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, _, err := env.ReadFileRichAndBytesCtx(context.Background(), path, nil, nil)
	runtime.ReadMemStats(&after)
	rle, capped := errors.AsType[*ReadLimitError](err)
	if !capped {
		t.Fatalf("ReadFileRichAndBytesCtx(oversize) err = %v, want the read-limit refusal", err)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("refusing an oversize file allocated %d bytes, want the refusal before any read", allocated)
	}
}

// writeDenseOversize writes a real (non-sparse) file of NUL-free bytes one
// past the whole-file read cap, so no later NUL-byte or truncation check can
// masquerade as the cap's refusal.
func writeDenseOversize(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create dense oversize: %v", err)
	}
	defer f.Close()
	chunk := bytes.Repeat([]byte("a"), 1<<20)
	for written := int64(0); written < MaxWholeFileReadBytes; written += 1 << 20 {
		if _, err := f.Write(chunk); err != nil {
			t.Fatalf("write dense oversize: %v", err)
		}
	}
	if _, err := f.WriteString("a"); err != nil {
		t.Fatalf("write dense oversize tail: %v", err)
	}
}

// wrappingFS wraps every file it opens, the SetFs-supported shape that hides
// the bare *os.File handle a type assertion would key on. The admission the
// off arm enforces must hold through it exactly as for a bare handle.
type wrappingFS struct{ afero.Fs }

func (w wrappingFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := w.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return wrappedFile{f}, nil
}

type wrappedFile struct{ afero.File }

// newWrappedEnv returns an off-arm environment whose OS-backed filesystem
// wraps every handle.
func newWrappedEnv(t *testing.T) (*LocalExecutionEnvironment, string) {
	t.Helper()
	dir := t.TempDir()
	return NewLocalExecutionEnvironment(dir).SetFs(wrappingFS{afero.NewOsFs()}), dir
}

// TestReadFileOffArmRefusesADeviceThroughAWrappedFilesystem pins the admission
// through a wrapped handle: /dev/null must be refused exactly as it is through
// a bare one, not read back as empty content (issue #4556).
func TestReadFileOffArmRefusesADeviceThroughAWrappedFilesystem(t *testing.T) {
	t.Parallel()
	env, _ := newWrappedEnv(t)
	_, err := env.ReadFile(os.DevNull, nil, nil)
	if !errors.Is(err, errNotRegularFile) {
		t.Fatalf("ReadFile(%s) through a wrapped handle err = %v, want the not-regular refusal", os.DevNull, err)
	}
}

// TestReadFileOffArmRefusesAFIFOThroughAWrappedFilesystem pins the same
// admission for a writerless named pipe through a wrapped handle: it must be
// refused, not read back as empty content.
func TestReadFileOffArmRefusesAFIFOThroughAWrappedFilesystem(t *testing.T) {
	t.Parallel()
	env, dir := newWrappedEnv(t)
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	_, err := env.ReadFile(fifo, nil, nil)
	if !errors.Is(err, errNotRegularFile) {
		t.Fatalf("ReadFile(FIFO) through a wrapped handle err = %v, want the not-regular refusal", err)
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestReadFileOffArmRefusesOversizeThroughAWrappedFilesystemBeforeReadingIt
// pins the stat-size refusal through a wrapped handle: an oversized regular
// file fails before a byte is read, not by reading to the cap first.
func TestReadFileOffArmRefusesOversizeThroughAWrappedFilesystemBeforeReadingIt(t *testing.T) {
	env, dir := newWrappedEnv(t)
	path := filepath.Join(dir, "oversize.log")
	sparseOversize(t, path)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, _, err := env.ReadFileRichAndBytesCtx(context.Background(), path, nil, nil)
	runtime.ReadMemStats(&after)
	if _, capped := errors.AsType[*ReadLimitError](err); !capped {
		t.Fatalf("ReadFileRichAndBytesCtx(oversize, wrapped) err = %v, want the read-limit refusal", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("refusing an oversize file through a wrapped handle allocated %d bytes, want the refusal before any read", allocated)
	}
}
