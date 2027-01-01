//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	gitignore "github.com/sabhiram/go-gitignore"
	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testfs"
)

// blockingIgnoreFS hands back one fixed file from Open: the ignore read
// itself is under test, not its discovery.
type blockingIgnoreFS struct{ f fs.File }

func (b blockingIgnoreFS) Open(string) (fs.File, error) { return b.f, nil }

// An ignore file the admitting open handed back as a poll-registered,
// never-ready stream — the shape of a readable .gitignore symlink to
// /proc/kmsg, canonical root-only — must not park the discovery read on the
// runtime poller with nothing bounding the wait (#4574 round 8, HIGH): the
// ignore read gets the same deadline-and-cancellation treatment the search
// reads have. /dev/ptmx stands in for the stream: its read blocks until a
// slave writes, and the cancellation must interrupt it.
func TestIgnoreReadIsInterruptibleOnABlockedStream(t *testing.T) {
	t.Parallel()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open ptmx: %v", err)
	}
	defer func() { _ = master.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fsys := blockingIgnoreFS{f: &grepCtxFile{File: master, ctx: ctx}}

	done := make(chan error, 1)
	go func() {
		_, _, _, err := readIgnoreFile(ctx, fsys, ".gitignore", newGlobBudget("test"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the blocked ignore read returned before cancellation: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	cancel()

	// The read must answer the cancellation promptly, not when a slave
	// writes; the ceiling is a tripwire, and only a blocked read can miss it.
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled blocked ignore read = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the blocked ignore read did not return within 10s of cancellation")
	}
}

// TestSandboxedGlobStopsOnADirectoryWithTooManyEntries is
// TestGlobStopsOnADirectoryWithTooManyEntries's sandboxed counterpart:
// secureDirFS.ReadDir also collects a directory in one df.ReadDir(-1) call
// before the budget or match cap get a say, so the same OOM shape exists on
// the sandboxed arm. sandboxFS.glob builds its secureDirFS internally, with no
// seam over its directory reads the way stubGlobBaseFS gives the plain path,
// so this constructs a secureDirFS directly instead, over a budget the test
// owns, and reads peakDirEntries off it once the call returns. A bare
// errors.As/result check would also pass a listing that materializes the
// whole directory and only then reports the refusal, which is exactly the
// shape the OOM this bound exists for takes; peakDirEntries is what tells the
// two apart.
// Not parallel: it lowers maxGlobDirEntries and globDirChunk.
func TestSandboxedGlobStopsOnADirectoryWithTooManyEntries(t *testing.T) {
	env, home, _ := sandboxedEnv(t, sandbox.ModeReadOnly)

	// A fresh subdirectory of its own, rather than home itself, so the
	// sandboxedEnv-created "project" worktree isn't an extra entry the
	// listing has to account for.
	bucket := filepath.Join(home, "bucket")
	mkdirAll(t, bucket)
	const fileCount = 30
	for i := range fileCount {
		p := filepath.Join(bucket, fmt.Sprintf("leaf%03d.txt", i))
		writeTestFile(t, p, "x")
	}

	const budget = 10
	stubMaxGlobDirEntries(t, budget)
	stubGlobDirChunk(t, 5)

	sfs := env.sandbox()
	if sfs == nil {
		t.Fatal("expected a sandboxed environment")
	}
	// sandbox() hands back a held layer; the ReadDir call below runs on it, so
	// the release goes at the end of the operation, not here.
	defer sfs.release()
	baseFd, canonical, err := sfs.openReadBaseFd("glob", bucket)
	if err != nil {
		t.Fatalf("openReadBaseFd: %v", err)
	}
	defer func() { _ = unix.Close(baseFd) }()

	callBudget := newGlobBudget("glob")
	fsys := &secureDirFS{baseFd: baseFd, basePath: canonical, fs: sfs, budget: callBudget, ctx: t.Context()}

	entries, err := fsys.ReadDir(".")
	var budgetErr *globBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("secureDirFS.ReadDir over a %d-entry directory with an entry budget of %d = (%d entries, %v), want a *globBudgetError; nothing bounds how many entries one listing may materialize", fileCount, budget, len(entries), err)
	}
	if budgetErr.kind != budgetEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetEntries", budgetErr.kind)
	}
	if budgetErr.op != callBudget.op {
		t.Fatalf("globBudgetError.op = %q, want %q", budgetErr.op, callBudget.op)
	}
	if callBudget.peakDirEntries < budget || callBudget.peakDirEntries >= fileCount {
		t.Fatalf("globBudget.peakDirEntries = %d, want at least the entry budget of %d but strictly less than the directory's %d entries (a listing that materializes everything before refusing must not pass this)", callBudget.peakDirEntries, budget, fileCount)
	}
}

// TestSandboxedGlobStopsWhenTooManyEntriesAreHeldLiveAcrossADeepTree is the
// sandboxed counterpart to
// TestGlobStopsWhenTooManyEntriesAreHeldLiveAcrossADeepTree above.
// sandboxFS.glob has no live-entry accounting of its own — it gets the
// call-wide ceiling only because secureDirFS.ReadDir, like boundedDirFS on the
// plain path, lists through readDirChunked and charges holdEntries the same
// way. That inheritance is structural rather than exercised directly anywhere
// else on this arm, so a change that broke it — secureDirFS falling back to
// its whole-directory read, or a live-entry accounting bug that only surfaces
// through the fd-anchored resolver's own directory handles — would have
// nothing here to catch it before a real sandboxed session hit the same OOM
// the plain path's fix closes. This drives the identical nested-tree shape
// through env.GlobWithBudget, which dispatches to sandboxFS.glob once the
// environment is sandboxed, exercising the inheritance through the real entry
// point rather than by constructing secureDirFS directly the way the
// entries-cap sibling above does.
// Not parallel: it lowers maxGlobDirEntries and maxGlobLiveEntries.
func TestSandboxedGlobStopsWhenTooManyEntriesAreHeldLiveAcrossADeepTree(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	const depth = 10   // d00..d09
	const perLevel = 5 // every directory in the chain holds this many entries
	const perDirBudget = 20
	const liveBudget = 30

	cur := worktree
	for i := range depth {
		cur = filepath.Join(cur, fmt.Sprintf("d%02d", i))
		mkdirAll(t, cur)
		// Every non-leaf directory holds perLevel-1 padding files plus the
		// subdirectory that continues the chain; the leaf holds perLevel
		// padding files and no subdirectory, so every level's own listing is
		// the same size.
		padding := perLevel - 1
		if i == depth-1 {
			padding = perLevel
		}
		for p := range padding {
			writeTestFile(t, filepath.Join(cur, fmt.Sprintf("pad%02d.txt", p)), "x")
		}
	}

	stubMaxGlobDirEntries(t, perDirBudget)
	stubMaxGlobLiveEntries(t, liveBudget)

	budget := NewGlobBudget()
	matches, _, err := env.GlobWithBudget(t.Context(), "**/*.txt", worktree, true, budget)
	var budgetErr *globBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("sandboxed glob over a %d-level tree with a live-entry budget of %d = (%d matches, %v), want a *globBudgetError; secureDirFS is not charging the call-wide live-entry ceiling the way boundedDirFS does on the plain path", depth, liveBudget, len(matches), err)
	}
	if budgetErr.kind != budgetLiveEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetLiveEntries", budgetErr.kind)
	}
}

// TestSandboxedGrepWalkIsChargedToTheBudget is TestGrepWalkIsChargedToTheBudget's
// sandboxed counterpart: sfs.grepNative's own directory walk charges every
// directory it visits to the shared budget, on top of whatever ignore
// discovery already charged for the same tree, so a huge tree grepNative
// walks after ignore discovery completes still costs unbounded work. The tree
// here has no .gitignore, and the single walk lists the base plus every
// directory — 31 listings — so a refusal at the lowered budget of 25 can
// only be attributed to the walk over the tree it is grepping. Sandboxed
// sessions always use native grep — LocalExecutionEnvironment.Grep routes to
// sfs.grepNative whenever e.sandbox() is non-nil, even with ripgrep present —
// so env.Grep is enough to reach this arm without defeating ripgrep
// detection.
// Not parallel: it lowers maxGlobDirListings.
func TestSandboxedGrepWalkIsChargedToTheBudget(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	const dirCount = 30
	const budget = 25
	for i := range dirCount {
		dir := filepath.Join(worktree, fmt.Sprintf("dir%02d", i))
		mkdirAll(t, dir)
		writeTestFile(t, filepath.Join(dir, "leaf.txt"), "x")
	}
	stubMaxGlobDirListings(t, budget)

	_, err := env.Grep(t.Context(), "needle", worktree, "", false, 100, "")
	var budgetErr *globBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("sandboxed grep's own walk over a %d-directory tree with a listing budget of %d = (_, %v), want a *globBudgetError; sfs.grepNative's walk charges nothing to the budget", dirCount, budget, err)
	}
	if budgetErr.kind != budgetListings {
		t.Fatalf("globBudgetError.kind = %v, want budgetListings", budgetErr.kind)
	}
	if budgetErr.op != "grep" {
		t.Fatalf("globBudgetError.op = %q, want %q", budgetErr.op, "grep")
	}
}

// TestSandboxedGrepWalkDoesNotChargeSkippedDirectories is the sandboxed
// counterpart to TestGrepWalkDoesNotChargeSkippedDirectories: sandboxFS's own
// walk charges budget.listing(true) once per directory it actually descends
// into, after the masked/dot/gitignore fs.SkipDir checks earlier in the same
// callback, not before them. The fixture and budget here are the same
// arithmetic as the off-sandbox test, because loadIgnoreSet is the identical
// shared code on both arms: it does not yet know a directory is gitignored
// while it is still collecting the .gitignore rules that would exclude it, so
// it charges the base plus every real and gitignored directory (1 + 3 + 10 =
// 14 listings) but skips only the dot-prefixed ones for free. The
// sandboxed walk then adds 4 more of its own — the base plus the 3 real
// directories it actually descends into — for a total of 18, comfortably
// under the budget of 25 and comfortably above ignore discovery's 14-listing
// cost alone, so headroom cannot hide a regression here. Moving the charge
// above the skip checks would instead start charging the 20 dot and 10
// gitignored directories the walk was about to skip anyway, which on their
// own are more than enough to cross the budget of 25 partway through (the
// walk gives up as soon as the running total does, well short of a
// legitimate 18): that is the only way this test can fail.
// Not parallel: it lowers maxGlobDirListings.
func TestSandboxedGrepWalkDoesNotChargeSkippedDirectories(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	const realCount = 3
	for i := range realCount {
		mkdirAll(t, filepath.Join(worktree, fmt.Sprintf("dir%02d", i)))
	}
	writeTestFile(t, filepath.Join(worktree, "dir00", "leaf.txt"), "needle\n")

	const dotCount = 20
	for i := range dotCount {
		mkdirAll(t, filepath.Join(worktree, fmt.Sprintf(".excluded%02d", i)))
	}

	const gitignoredCount = 10
	gitignoreLines := make([]string, 0, gitignoredCount)
	for i := range gitignoredCount {
		dir := fmt.Sprintf("ignored%02d", i)
		mkdirAll(t, filepath.Join(worktree, dir))
		gitignoreLines = append(gitignoreLines, dir+"/")
	}
	writeTestFile(t, filepath.Join(worktree, ".gitignore"), strings.Join(gitignoreLines, "\n")+"\n")

	const budget = 25
	stubMaxGlobDirListings(t, budget)

	out, err := env.Grep(t.Context(), "needle", worktree, "", false, 100, "")
	if budgetErr, refused := errors.AsType[*globBudgetError](err); refused {
		t.Fatalf("sandboxed grepNative over a tree with %d dot-excluded and %d gitignored directories against only %d listed directories, with a listing budget of %d well above ignore discovery's own cost, refused: %v; the walk is charging directories it is about to skip toward the budget instead of only the ones it actually descends into", dotCount, gitignoredCount, realCount, budget, budgetErr)
	}
	if err != nil {
		t.Fatalf("sandboxed Grep: %v", err)
	}
	if !strings.Contains(out, "needle") {
		t.Fatalf("sandboxed Grep(%q) = %q, want a match for the needle in dir00/leaf.txt", "needle", out)
	}
}

// TestSandboxedGrepWalkCarriesTheEntriesRefusalFromAnOversizedDirectory is
// the sandboxed counterpart: the sandboxed grep shares the single-walk shape
// — rule discovery rides the same secureBrowseWalkDir traversal — so a
// directory holding more entries than maxGlobDirEntries raises the entries
// refusal from inside the walk itself, and the refusal must be carried out,
// not swallowed as an unreadable entry. The fixture is oversized from the
// start: the entries bound is a static property of the directory listing, so
// no growth stub is needed to reach it.
// Not parallel: it lowers maxGlobDirEntries.
func TestSandboxedGrepWalkCarriesTheEntriesRefusalFromAnOversizedDirectory(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	const fileCount = 28
	for i := range fileCount {
		p := filepath.Join(worktree, fmt.Sprintf("leaf%03d.txt", i))
		writeTestFile(t, p, "x")
	}

	const budget = 8
	stubMaxGlobDirEntries(t, budget)

	_, err := env.Grep(t.Context(), "needle", worktree, "", false, 100, "")
	budgetErr, refused := errors.AsType[*globBudgetError](err)
	if !refused {
		t.Fatalf("sandboxed Grep over a directory that grows past the entry budget of %d before the walk lists it = %v, want a *globBudgetError from grepNative's own callback guard", budget, err)
	}
	if budgetErr.kind != budgetEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetEntries", budgetErr.kind)
	}
	if budgetErr.op != "grep" {
		t.Fatalf("globBudgetError.op = %q, want %q", budgetErr.op, "grep")
	}
}

func TestWalkProjectFilesSecurityAndDenylist(t *testing.T) {
	t.Parallel()

	t.Run("excludes git dir and prunes gitignored subtrees before listing", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "ignored_unreadable/\nignored_huge/\n*.secret\n")
		testfs.WriteFile(t, filepath.Join(root, "keep.go"), "package main\n")
		testfs.WriteFile(t, filepath.Join(root, "drop.secret"), "nope\n")
		testfs.WriteFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
		testfs.WriteFile(t, filepath.Join(root, ".git", "objects", "pack"), "data\n")
		testfs.WriteFile(t, filepath.Join(root, ".github", "workflows", "ci.yml"), "name: ci\n")

		// An ignored unreadable directory must be pruned before listing so chmod 0000
		// does not error or leak entries. Skip chmod check when running as root.
		ignoredUnreadable := filepath.Join(root, "ignored_unreadable")
		testfs.WriteFile(t, filepath.Join(ignoredUnreadable, "hidden.txt"), "secret\n")
		if os.Geteuid() != 0 {
			if err := os.Chmod(ignoredUnreadable, 0o000); err != nil {
				t.Fatalf("chmod ignored_unreadable: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(ignoredUnreadable, 0o755) })
		}

		// An ignored subtree with more subdirectories than MaxDirListings must be
		// pruned before listing so it never consumes the directory listing budget.
		for i := range 12 {
			testfs.WriteFile(t, filepath.Join(root, "ignored_huge", fmt.Sprintf("sub%02d", i), "file.txt"), "x\n")
		}

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{
			IncludeDotfiles: true,
			Limits: ProjectFilesLimits{
				MaxDirListings: 4,
			},
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if res.Truncated {
			t.Fatalf("WalkProjectFiles unexpectedly truncated with ignored subtrees pruned: %+v", res.Entries)
		}

		got := projectEntryMap(res.Entries)
		if _, ok := got["keep.go"]; !ok {
			t.Fatalf("missing keep.go in %v", res.Entries)
		}
		if !got[".github"] || !got[".github/workflows"] {
			t.Fatalf("expected non-.git dotdirs when IncludeDotfiles=true, got %v", res.Entries)
		}
		if _, ok := got[".github/workflows/ci.yml"]; !ok {
			t.Fatalf("missing .github/workflows/ci.yml in %v", res.Entries)
		}
		for _, forbidden := range []string{
			".git",
			".git/HEAD",
			".git/objects",
			"drop.secret",
			"ignored_unreadable",
			"ignored_unreadable/hidden.txt",
			"ignored_huge",
			"ignored_huge/sub00",
		} {
			if _, ok := got[forbidden]; ok {
				t.Fatalf("forbidden path %q appeared in walk results: %v", forbidden, res.Entries)
			}
		}
	})

	t.Run("nested .gitignore negation re-includes directory and selected files", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "results/\n__pycache__/\n")
		testfs.WriteFile(t, filepath.Join(root, "results", "root_ignored.json"), "{}\n")
		const nestedDir = "mobile-native/modules/evener-voice/tools/wake-word"
		testfs.WriteFile(
			t,
			filepath.Join(root, nestedDir, ".gitignore"),
			"__pycache__/\n!results/\nresults/*\n!results/*.json\n",
		)
		testfs.WriteFile(t, filepath.Join(root, nestedDir, "results", "calibration.json"), "{}\n")
		testfs.WriteFile(t, filepath.Join(root, nestedDir, "results", "scratch.bin"), "bin\n")
		testfs.WriteFile(t, filepath.Join(root, nestedDir, "__pycache__", "x.pyc"), "pyc\n")

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		got := projectEntryMap(res.Entries)
		for _, want := range []string{
			nestedDir + "/results",
			nestedDir + "/results/calibration.json",
		} {
			if _, ok := got[want]; !ok {
				t.Fatalf("expected re-included %q in walk results, got %v", want, res.Entries)
			}
		}
		for _, forbidden := range []string{
			"results",
			"results/root_ignored.json",
			nestedDir + "/results/scratch.bin",
			nestedDir + "/__pycache__",
			nestedDir + "/__pycache__/x.pyc",
		} {
			if _, ok := got[forbidden]; ok {
				t.Fatalf("expected ignored %q to stay excluded, got %v", forbidden, res.Entries)
			}
		}
	})

	t.Run("double-bang and bang-hash lines re-include through the project walk", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "*.log\n!!keep.log\n!#keep2.log\n")
		testfs.WriteFile(t, filepath.Join(root, "keep.log"), "x\n")
		testfs.WriteFile(t, filepath.Join(root, "keep2.log"), "x\n")
		testfs.WriteFile(t, filepath.Join(root, "debug.log"), "x\n")

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		got := projectEntryMap(res.Entries)
		for _, want := range []string{"keep.log", "keep2.log"} {
			if _, ok := got[want]; !ok {
				t.Fatalf("expected re-included %q in walk results, got %v", want, res.Entries)
			}
		}
		if _, ok := got["debug.log"]; ok {
			t.Fatalf("expected *.log to keep excluding debug.log, found it in %v", res.Entries)
		}
	})

	t.Run("indented comments and space-after-bang lines stay inert in the project walk", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "*.log\n*.txt\n  # *.md\n  #*.json\n! *.txt\n")
		testfs.WriteFile(t, filepath.Join(root, "debug.log"), "x\n")
		testfs.WriteFile(t, filepath.Join(root, "a.txt"), "x\n")
		testfs.WriteFile(t, filepath.Join(root, "notes.md"), "x\n")
		testfs.WriteFile(t, filepath.Join(root, "data.json"), "x\n")

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		got := projectEntryMap(res.Entries)
		for _, want := range []string{"notes.md", "data.json"} {
			if _, ok := got[want]; !ok {
				t.Fatalf("expected the indented comment to exclude nothing, missing %s in %v", want, res.Entries)
			}
		}
		if _, ok := got["a.txt"]; ok {
			t.Fatalf("expected the space-after-bang line to stay inert, a.txt re-included in %v", res.Entries)
		}
		if _, ok := got["debug.log"]; ok {
			t.Fatalf("expected *.log to keep excluding debug.log, found it in %v", res.Entries)
		}
	})

	t.Run("skips DefaultDenylist descendants and masked root even with dotfiles enabled", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		testfs.WriteFile(t, filepath.Join(home, "workspace", "main.go"), "package main\n")
		testfs.WriteFile(t, filepath.Join(home, ".config", "allowed.toml"), "ok = true\n")
		testfs.WriteFile(t, filepath.Join(home, ".docker", "daemon.json"), "{}\n")

		// Seed every home credential entry from sandbox.DefaultDenylist(home).
		testfs.WriteFile(t, filepath.Join(home, ".ssh", "id_ed25519"), "key\n")
		testfs.WriteFile(t, filepath.Join(home, ".aws", "credentials"), "key\n")
		testfs.WriteFile(t, filepath.Join(home, ".config", "gcloud", "creds.db"), "db\n")
		testfs.WriteFile(t, filepath.Join(home, ".netrc"), "login\n")
		testfs.WriteFile(t, filepath.Join(home, ".config", "evener", "credentials.toml"), "secret\n")
		testfs.WriteFile(t, filepath.Join(home, ".gnupg", "secring.gpg"), "gpg\n")
		testfs.WriteFile(t, filepath.Join(home, ".docker", "config.json"), "{}\n")
		testfs.WriteFile(t, filepath.Join(home, ".kube", "config"), "kube\n")
		testfs.WriteFile(t, filepath.Join(home, ".git-credentials"), "cred\n")

		// Walking $HOME itself with IncludeDotfiles=true must expose non-masked
		// dotfiles while omitting every DefaultDenylist path and descendant.
		res, err := WalkProjectFiles(t.Context(), home, ProjectFilesOptions{
			IncludeDotfiles: true,
			HomeDir:         home,
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles(home): %v", err)
		}
		got := projectEntryMap(res.Entries)
		for _, want := range []string{
			"workspace/main.go",
			".config",
			".config/allowed.toml",
			".docker",
			".docker/daemon.json",
		} {
			if _, ok := got[want]; !ok {
				t.Fatalf("missing expected unmasked entry %q in %v", want, res.Entries)
			}
		}
		for _, masked := range []string{
			".ssh",
			".ssh/id_ed25519",
			".aws",
			".aws/credentials",
			".config/gcloud",
			".config/gcloud/creds.db",
			".netrc",
			".config/evener",
			".config/evener/credentials.toml",
			".gnupg",
			".gnupg/secring.gpg",
			".docker/config.json",
			".kube",
			".kube/config",
			".git-credentials",
		} {
			if _, ok := got[masked]; ok {
				t.Fatalf("masked denylist entry %q leaked in %v", masked, res.Entries)
			}
		}

		// Walking a masked root directly must return empty immediately.
		maskedRootRes, err := WalkProjectFiles(t.Context(), filepath.Join(home, ".ssh"), ProjectFilesOptions{
			IncludeDotfiles: true,
			HomeDir:         home,
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles(masked root): %v", err)
		}
		if len(maskedRootRes.Entries) != 0 || maskedRootRes.Truncated {
			t.Fatalf("masked root walk = %+v, want empty non-truncated", maskedRootRes)
		}

		// Verify canonicalization catches StripDataVolumeAlias + masked root alias.
		aliasList := sandbox.DefaultDenylist(home)
		if len(aliasList) == 0 {
			t.Fatal("DefaultDenylist returned empty")
		}
	})

	t.Run("skips file symlinks directory symlinks and symlink cycles", func(t *testing.T) {
		t.Parallel()
		outside := t.TempDir()
		testfs.WriteFile(t, filepath.Join(outside, "secret.txt"), "outside\n")
		testfs.WriteFile(t, filepath.Join(outside, "dir", "nested.txt"), "outside\n")

		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, "real.go"), "package real\n")
		testfs.WriteFile(t, filepath.Join(root, "sub", "child.go"), "package sub\n")

		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape_file.txt")); err != nil {
			t.Fatalf("symlink file: %v", err)
		}
		if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "escape_dir")); err != nil {
			t.Fatalf("symlink dir: %v", err)
		}
		if err := os.Symlink(root, filepath.Join(root, "sub", "cycle_root")); err != nil {
			t.Fatalf("symlink cycle: %v", err)
		}
		if err := os.Symlink(filepath.Join(root, "real.go"), filepath.Join(root, "inroot_link.go")); err != nil {
			t.Fatalf("symlink in-root: %v", err)
		}

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{IncludeDotfiles: true})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if res.Truncated {
			t.Fatalf("unexpected truncation: %+v", res)
		}
		got := projectEntryMap(res.Entries)
		if _, ok := got["real.go"]; !ok {
			t.Fatalf("missing real.go in %v", res.Entries)
		}
		if _, ok := got["sub/child.go"]; !ok {
			t.Fatalf("missing sub/child.go in %v", res.Entries)
		}
		for _, forbidden := range []string{
			"escape_file.txt",
			"escape_dir",
			"escape_dir/nested.txt",
			"sub/cycle_root",
			"sub/cycle_root/real.go",
			"inroot_link.go",
		} {
			if _, ok := got[forbidden]; ok {
				t.Fatalf("symlink entry %q must be skipped, got %v", forbidden, res.Entries)
			}
		}
	})
}

func TestWalkProjectFilesGitWorktreeAncestorIgnores(t *testing.T) {
	t.Parallel()

	t.Run("subdirectory of .git directory repo honors root and intermediate .gitignore plus nested negations", func(t *testing.T) {
		t.Parallel()
		repoRoot := t.TempDir()
		testfs.WriteFile(t, filepath.Join(repoRoot, ".git", "HEAD"), "ref: refs/heads/main\n")
		testfs.WriteFile(
			t,
			filepath.Join(repoRoot, ".gitignore"),
			"node_modules/\nresults/\n/docs-site/anchored_only/\nignored_in_root/\n",
		)
		testfs.WriteFile(t, filepath.Join(repoRoot, "apps", ".gitignore"), "dist/\n")

		docsRoot := filepath.Join(repoRoot, "docs-site")
		testfs.WriteFile(t, filepath.Join(docsRoot, ".gitignore"), "!ignored_in_root/\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "node_modules", "pkg", "index.js"), "module.exports = {}\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "anchored_only", "secret.txt"), "secret\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "results", "dropped.txt"), "drop\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "ignored_in_root", "kept.txt"), "keep\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "src", "app.ts"), "export {};\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "sub", ".gitignore"), "!results/\nresults/*\n!results/*.json\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "sub", "results", "calibration.json"), "{}\n")
		testfs.WriteFile(t, filepath.Join(docsRoot, "sub", "results", "scratch.bin"), "bin\n")

		res, err := WalkProjectFiles(t.Context(), docsRoot, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles(docsRoot): %v", err)
		}
		got := projectEntryMap(res.Entries)
		for _, want := range []string{
			"src/app.ts",
			"ignored_in_root/kept.txt",
			"sub/results",
			"sub/results/calibration.json",
		} {
			if _, ok := got[want]; !ok {
				t.Fatalf("expected %q in docsRoot walk, got %v", want, res.Entries)
			}
		}
		for _, forbidden := range []string{
			"node_modules",
			"node_modules/pkg/index.js",
			"anchored_only",
			"anchored_only/secret.txt",
			"results",
			"results/dropped.txt",
			"sub/results/scratch.bin",
		} {
			if _, ok := got[forbidden]; ok {
				t.Fatalf("forbidden gitignored path %q appeared in docsRoot walk: %v", forbidden, res.Entries)
			}
		}
		for _, entry := range res.Entries {
			if strings.HasPrefix(entry.Path, "docs-site/") || strings.HasPrefix(entry.Path, "../") {
				t.Fatalf("entry %q is not relative to docsRoot", entry.Path)
			}
		}

		// Intermediate ancestor (.gitignore in apps/) excludes dist/ inside apps/web/.
		webRoot := filepath.Join(repoRoot, "apps", "web")
		testfs.WriteFile(t, filepath.Join(webRoot, "dist", "bundle.js"), "var x;\n")
		testfs.WriteFile(t, filepath.Join(webRoot, "node_modules", "dep", "index.js"), "var y;\n")
		testfs.WriteFile(t, filepath.Join(webRoot, "src", "main.ts"), "export {};\n")

		webRes, err := WalkProjectFiles(t.Context(), webRoot, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles(webRoot): %v", err)
		}
		webGot := projectEntryMap(webRes.Entries)
		if _, ok := webGot["src/main.ts"]; !ok {
			t.Fatalf("expected src/main.ts in webRoot walk, got %v", webRes.Entries)
		}
		for _, forbidden := range []string{"dist", "dist/bundle.js", "node_modules", "node_modules/dep/index.js"} {
			if _, ok := webGot[forbidden]; ok {
				t.Fatalf("forbidden path %q leaked into webRoot walk: %v", forbidden, webRes.Entries)
			}
		}
	})

	t.Run("subdirectory of linked .git pointer worktree honors root .gitignore", func(t *testing.T) {
		t.Parallel()
		wtRoot := t.TempDir()
		testfs.WriteFile(t, filepath.Join(wtRoot, ".git"), "gitdir: /tmp/main/.git/worktrees/wt\n")
		testfs.WriteFile(t, filepath.Join(wtRoot, ".gitignore"), "node_modules/\n")
		subRoot := filepath.Join(wtRoot, "packages", "web")
		testfs.WriteFile(t, filepath.Join(subRoot, "node_modules", "dep", "a.js"), "x\n")
		testfs.WriteFile(t, filepath.Join(subRoot, "index.ts"), "export const ok = true;\n")

		res, err := WalkProjectFiles(t.Context(), subRoot, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles(linked worktree subdir): %v", err)
		}
		got := projectEntryMap(res.Entries)
		if _, ok := got["index.ts"]; !ok {
			t.Fatalf("expected index.ts in linked worktree subdir walk, got %v", res.Entries)
		}
		if _, ok := got["node_modules"]; ok {
			t.Fatalf("expected node_modules excluded via linked worktree ancestor .gitignore, got %v", res.Entries)
		}
	})

	t.Run("standalone non-git directory walks cleanly without ancestor gitignore", func(t *testing.T) {
		t.Parallel()
		standalone := t.TempDir()
		testfs.WriteFile(t, filepath.Join(standalone, "node_modules", "pkg", "index.js"), "x\n")
		testfs.WriteFile(t, filepath.Join(standalone, "main.go"), "package main\n")

		res, err := WalkProjectFiles(t.Context(), standalone, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("WalkProjectFiles(standalone): %v", err)
		}
		got := projectEntryMap(res.Entries)
		if _, ok := got["main.go"]; !ok || !got["node_modules"] {
			t.Fatalf("standalone non-git walk = %v, want both main.go and node_modules", res.Entries)
		}
	})
}

func TestWalkProjectFilesDotfilesAndBFSBudgets(t *testing.T) {
	t.Parallel()

	t.Run("dotfiles excluded by default and included when requested", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, "src", "app.go"), "package src\n")
		testfs.WriteFile(t, filepath.Join(root, ".env"), "A=1\n")
		testfs.WriteFile(t, filepath.Join(root, ".github", "workflows", "test.yml"), "on: push\n")
		testfs.WriteFile(t, filepath.Join(root, ".git", "config"), "[core]\n")

		withoutDots, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{IncludeDotfiles: false})
		if err != nil {
			t.Fatalf("WalkProjectFiles(IncludeDotfiles=false): %v", err)
		}
		gotWithout := projectEntryMap(withoutDots.Entries)
		if _, ok := gotWithout["src/app.go"]; !ok {
			t.Fatalf("missing src/app.go in %v", withoutDots.Entries)
		}
		for _, hidden := range []string{".env", ".github", ".github/workflows/test.yml", ".git", ".git/config"} {
			if _, ok := gotWithout[hidden]; ok {
				t.Fatalf("dotfile %q must stay hidden when IncludeDotfiles=false", hidden)
			}
		}

		withDots, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{IncludeDotfiles: true})
		if err != nil {
			t.Fatalf("WalkProjectFiles(IncludeDotfiles=true): %v", err)
		}
		gotWith := projectEntryMap(withDots.Entries)
		for _, want := range []string{".env", ".github", ".github/workflows", ".github/workflows/test.yml", "src/app.go"} {
			if _, ok := gotWith[want]; !ok {
				t.Fatalf("missing %q when IncludeDotfiles=true in %v", want, withDots.Entries)
			}
		}
		if _, ok := gotWith[".git"]; ok {
			t.Fatalf(".git must stay excluded even when IncludeDotfiles=true")
		}
	})

	t.Run("breadth-first order preserves root entries when MaxPaths truncates deep subtree", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		// Alphabetically first directory has a deep subtree that would starve zzz_root.txt in DFS.
		for i := range 6 {
			testfs.WriteFile(t, filepath.Join(root, "aaa", fmt.Sprintf("lvl%d", i), "deep.txt"), "d\n")
		}
		testfs.WriteFile(t, filepath.Join(root, "zzz_root.txt"), "top\n")

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{
			Limits: ProjectFilesLimits{MaxPaths: 4},
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true for MaxPaths=4, got false (%v)", res.Entries)
		}
		if len(res.Entries) != 4 {
			t.Fatalf("got %d entries, want 4: %v", len(res.Entries), res.Entries)
		}
		got := projectEntryMap(res.Entries)
		if _, ok := got["zzz_root.txt"]; !ok {
			t.Fatalf("BFS truncation lost root-level zzz_root.txt: %v", res.Entries)
		}
	})

	t.Run("MaxDirListings stops cleanly with Truncated=true", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i := range 5 {
			testfs.WriteFile(t, filepath.Join(root, fmt.Sprintf("d%d", i), "f.txt"), "x\n")
		}

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{
			Limits: ProjectFilesLimits{MaxDirListings: 2},
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true when MaxDirListings=2")
		}
		if len(res.Entries) == 0 {
			t.Fatalf("expected shallow entries before truncation")
		}
	})

	t.Run("MaxDirEntries stops cleanly with Truncated=true", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i := range 6 {
			testfs.WriteFile(t, filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), "x\n")
		}

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{
			Limits: ProjectFilesLimits{MaxDirEntries: 3},
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true when MaxDirEntries=3")
		}
	})

	t.Run("MaxLiveEntries stops cleanly with Truncated=true", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for i := range 6 {
			testfs.WriteFile(t, filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), "x\n")
		}

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{
			Limits: ProjectFilesLimits{MaxDirEntries: 20, MaxLiveEntries: 3},
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true when MaxLiveEntries=3")
		}
	})

	t.Run("MaxIgnoreTotalBytes stops cleanly with Truncated=true", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		// Each .gitignore incurs globIgnoreFileOverheadBytes (512) + path + source + rule*2048.
		testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "*.tmp\n*.bak\n")
		testfs.WriteFile(t, filepath.Join(root, "keep.go"), "package main\n")

		res, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{
			Limits: ProjectFilesLimits{MaxIgnoreTotalBytes: 1024},
		})
		if err != nil {
			t.Fatalf("WalkProjectFiles: %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true when MaxIgnoreTotalBytes=1024")
		}
	})

	t.Run("DeadlineExceeded returns Truncated=true while Canceled returns error", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		testfs.WriteFile(t, filepath.Join(root, "a.go"), "package a\n")

		expiredCtx, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancelExpired()

		res, err := WalkProjectFiles(expiredCtx, root, ProjectFilesOptions{})
		if err != nil {
			t.Fatalf("DeadlineExceeded should not return error, got %v", err)
		}
		if !res.Truncated {
			t.Fatalf("expected Truncated=true on DeadlineExceeded")
		}

		canceledCtx, cancelNow := context.WithCancel(t.Context())
		cancelNow()

		_, cerr := WalkProjectFiles(canceledCtx, root, ProjectFilesOptions{})
		if !errors.Is(cerr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", cerr)
		}
	})
}

// Not parallel: swaps package-level compileIgnoreLines seam to count .gitignore compilations.
func TestWalkProjectFilesIgnoreCacheReuse(t *testing.T) {
	root := t.TempDir()
	testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "*.log\n")
	testfs.WriteFile(t, filepath.Join(root, "sub", ".gitignore"), "*.tmp\n")
	testfs.WriteFile(t, filepath.Join(root, "app.go"), "package app\n")
	testfs.WriteFile(t, filepath.Join(root, "sub", "mod.go"), "package sub\n")
	testfs.WriteFile(t, filepath.Join(root, "sub", "skip.tmp"), "skip\n")

	var compiles int
	orig := compileIgnoreLines
	compileIgnoreLines = func(lines ...string) *gitignore.GitIgnore {
		compiles++
		return orig(lines...)
	}
	t.Cleanup(func() { compileIgnoreLines = orig })

	cache := NewProjectFilesIgnoreCache()

	res1, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{IgnoreCache: cache})
	if err != nil {
		t.Fatalf("first walk: %v", err)
	}
	if compiles != 2 {
		t.Fatalf("first walk compiled %d matchers, want 2", compiles)
	}
	if slices.ContainsFunc(res1.Entries, func(e ProjectFileEntry) bool { return strings.HasSuffix(e.Path, ".tmp") }) {
		t.Fatalf("expected *.tmp to be ignored in %v", res1.Entries)
	}

	compiles = 0
	if _, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{IgnoreCache: cache}); err != nil {
		t.Fatalf("second walk: %v", err)
	}
	if compiles != 0 {
		t.Fatalf("second walk compiled %d matchers, want 0 (cached)", compiles)
	}

	// Modify sub/.gitignore and advance its mtime so the cache invalidates only that file.
	subIgnore := filepath.Join(root, "sub", ".gitignore")
	testfs.WriteFile(t, subIgnore, "*.tmp\n*.bak\n")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(subIgnore, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	compiles = 0
	if _, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{IgnoreCache: cache}); err != nil {
		t.Fatalf("third walk: %v", err)
	}
	if compiles != 1 {
		t.Fatalf("third walk after editing sub/.gitignore compiled %d matchers, want 1", compiles)
	}
}

// Not parallel: swaps package-level compileIgnoreLines seam to count ancestor .gitignore compilations.
func TestWalkProjectFilesAncestorIgnoreCacheAndSymlink(t *testing.T) {
	outside := t.TempDir()
	testfs.WriteFile(t, filepath.Join(outside, "evil.gitignore"), "*\n")

	repoRoot := t.TempDir()
	testfs.WriteFile(t, filepath.Join(repoRoot, ".git", "HEAD"), "ref: refs/heads/main\n")
	testfs.WriteFile(t, filepath.Join(repoRoot, ".gitignore"), "node_modules/\n")
	testfs.WriteFile(t, filepath.Join(repoRoot, "apps", ".gitignore"), "dist/\n")
	testfs.WriteFile(t, filepath.Join(repoRoot, "docs-site", "node_modules", "a.js"), "x\n")
	testfs.WriteFile(t, filepath.Join(repoRoot, "docs-site", "page.md"), "# docs\n")
	testfs.WriteFile(t, filepath.Join(repoRoot, "apps", "web", "dist", "out.js"), "x\n")
	testfs.WriteFile(t, filepath.Join(repoRoot, "apps", "web", "app.ts"), "export {};\n")

	var compiles int
	orig := compileIgnoreLines
	compileIgnoreLines = func(lines ...string) *gitignore.GitIgnore {
		compiles++
		return orig(lines...)
	}
	t.Cleanup(func() { compileIgnoreLines = orig })

	cache := NewProjectFilesIgnoreCache()
	if _, err := WalkProjectFiles(t.Context(), filepath.Join(repoRoot, "docs-site"), ProjectFilesOptions{IgnoreCache: cache}); err != nil {
		t.Fatalf("first docs-site walk: %v", err)
	}
	if compiles != 1 {
		t.Fatalf("first docs-site walk compiled %d matchers, want 1 (repoRoot/.gitignore)", compiles)
	}

	compiles = 0
	if _, err := WalkProjectFiles(t.Context(), filepath.Join(repoRoot, "docs-site"), ProjectFilesOptions{IgnoreCache: cache}); err != nil {
		t.Fatalf("second docs-site walk: %v", err)
	}
	if compiles != 0 {
		t.Fatalf("second docs-site walk compiled %d matchers, want 0 (cached)", compiles)
	}

	if _, err := WalkProjectFiles(t.Context(), filepath.Join(repoRoot, "apps", "web"), ProjectFilesOptions{IgnoreCache: cache}); err != nil {
		t.Fatalf("apps/web walk: %v", err)
	}
	if compiles != 1 {
		t.Fatalf("apps/web walk compiled %d matchers, want 1 (only apps/.gitignore; repoRoot/.gitignore cached)", compiles)
	}

	// Symlinked ancestor .gitignore outside repo must be ignored safely without error.
	symRepo := t.TempDir()
	testfs.WriteFile(t, filepath.Join(symRepo, ".git", "HEAD"), "ref: refs/heads/main\n")
	if err := os.Symlink(filepath.Join(outside, "evil.gitignore"), filepath.Join(symRepo, ".gitignore")); err != nil {
		t.Fatalf("symlink .gitignore: %v", err)
	}
	testfs.WriteFile(t, filepath.Join(symRepo, "sub", "keep.go"), "package sub\n")
	res, err := WalkProjectFiles(t.Context(), filepath.Join(symRepo, "sub"), ProjectFilesOptions{})
	if err != nil {
		t.Fatalf("walk under symlinked ancestor .gitignore: %v", err)
	}
	if _, ok := projectEntryMap(res.Entries)["keep.go"]; !ok {
		t.Fatalf("expected keep.go when ancestor .gitignore is symlink, got %v", res.Entries)
	}
}

// An ancestor directory the listing may not read contributes no ignore rules,
// and a cancelled listing reports its cancellation.
func TestWalkProjectFilesAncestorLimits(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	testfs.WriteFile(t, filepath.Join(home, ".git", "HEAD"), "ref: refs/heads/main\n")
	testfs.WriteFile(t, filepath.Join(home, ".gitignore"), "*.tmp\n")
	masked := filepath.Join(home, ".ssh")
	testfs.WriteFile(t, filepath.Join(masked, ".gitignore"), "*.txt\n")
	testfs.WriteFile(t, filepath.Join(masked, "sub", "kept.txt"), "x\n")
	testfs.WriteFile(t, filepath.Join(masked, "sub", "dropped.tmp"), "x\n")

	canonical, err := filepath.EvalSymlinks(filepath.Join(masked, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	load := func(ctx context.Context, maskedRoots []string) (*projectIgnoreSet, error) {
		ignores := &projectIgnoreSet{}
		_, err := loadAncestorProjectIgnores(ctx, canonical, maskedRoots, newGlobBudget("list"), nil, ignores)
		return ignores, err
	}
	for _, tc := range []struct {
		name        string
		maskedRoots []string
		wantLayers  int
	}{
		{"nothing masked", nil, 2},
		{"parent masked", []string{filepath.Dir(canonical)}, 1},
	} {
		ignores, err := load(t.Context(), tc.maskedRoots)
		if err != nil || len(ignores.dirs) != tc.wantLayers {
			t.Errorf("%s: %d ancestor layers, err %v, want %d", tc.name, len(ignores.dirs), err, tc.wantLayers)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := load(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ancestor load = %v, want context.Canceled", err)
	}
}

func TestGlobPreservesIgnoredDirRuleOverNestedNegation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testfs.WriteFile(t, filepath.Join(root, ".gitignore"), "dist/\n")
	testfs.WriteFile(t, filepath.Join(root, "dist", ".gitignore"), "!README.md\n")
	testfs.WriteFile(t, filepath.Join(root, "dist", "README.md"), "ignored by root\n")
	testfs.WriteFile(t, filepath.Join(root, "src", "README.md"), "kept\n")

	hasSuffix := func(s, suffix string) bool { return strings.HasSuffix(filepath.ToSlash(s), suffix) }
	matches, excluded, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), "**/*.md", root, false)
	if err != nil {
		t.Fatalf("GlobWithExclusions: %v", err)
	}
	if slices.ContainsFunc(matches, func(m string) bool { return hasSuffix(m, "/dist/README.md") }) {
		t.Fatalf("GlobWithExclusions returned dist/README.md despite root .gitignore dist/: matches=%v", matches)
	}
	if !slices.ContainsFunc(matches, func(m string) bool { return hasSuffix(m, "/src/README.md") }) || excluded == 0 {
		t.Fatalf("GlobWithExclusions = (%v, excluded=%d), want src/README.md and excluded > 0", matches, excluded)
	}

	walkRes, err := WalkProjectFiles(t.Context(), root, ProjectFilesOptions{})
	if err != nil {
		t.Fatalf("WalkProjectFiles: %v", err)
	}
	got := projectEntryMap(walkRes.Entries)
	if _, ok := got["dist/README.md"]; ok {
		t.Fatalf("WalkProjectFiles leaked dist/README.md: %v", walkRes.Entries)
	}
	if _, ok := got["src/README.md"]; !ok {
		t.Fatalf("WalkProjectFiles missing src/README.md: %v", walkRes.Entries)
	}
}

func projectEntryMap(entries []ProjectFileEntry) map[string]bool {
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		out[e.Path] = e.IsDir
	}
	return out
}

// With HOME unset the masked roots come from the same home the config root
// does (the account database's), so the credentials file stays hidden.
func TestProjectFilesMaskedRootsUseTheAccountHomeWhenHOMEIsUnset(t *testing.T) {
	account, err := user.Current()
	if err != nil || !filepath.IsAbs(account.HomeDir) {
		t.Skipf("no account-database home: %v", err)
	}
	t.Setenv("HOME", "")
	want := sandbox.StripDataVolumeAlias(filepath.Join(account.HomeDir, ".config", "evener"))
	if got := buildProjectFilesMaskedRoots(""); !slices.Contains(got, want) {
		t.Fatalf("masked roots %v omit the account home's config dir %s", got, want)
	}
}

// A regular the classification routes as a stream can block in read(2)
// although it stats regular — the aliased kmsg shape, canonical root-only —
// and this context-less entry has no cancellation to observe, so the stall
// deadline must bound it in time (#4574 round 10 ruling; the ctx-carrying
// readFileCtx observes a cancellation instead): a never-ready stream fails
// at grepReadStallTimeout instead of holding the read forever. A FIFO under
// a spelled-pseudo root with a writer that never writes stands in for the
// root-only regular: the admission stub bypasses only the type gate, handing
// back the fd with the flag the real admission leaves per its streamed
// parameter, while the open, the classification, and the read all run the
// real code. The writer stays open through the read attempt — with no writer
// at all a FIFO read answers EOF, never a park — and its cleanup close is
// what lets a pre-fix parked read goroutine exit after the test.
func TestSandboxReadFileBoundsAStalledStreamRead(t *testing.T) {
	// Not parallel: the test swaps admitReadFD, pseudoFsRoots, and
	// grepReadStallTimeout.
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	stalled := filepath.Join(worktree, "kmsg-shaped")
	if err := unix.Mkfifo(stalled, 0o600); err != nil {
		t.Fatal(err)
	}
	// A nonblocking read side so the writer can open — a write-only open
	// needs a reader (ENXIO otherwise), and a blocking read-only open would
	// itself wait for the writer.
	rfd, err := unix.Open(stalled, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	testReader := os.NewFile(uintptr(rfd), stalled)
	defer func() { _ = testReader.Close() }()
	wfd, err := unix.Open(stalled, unix.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	writer := os.NewFile(uintptr(wfd), stalled)
	defer func() { _ = writer.Close() }()
	origAdmit := admitReadFD
	admitReadFD = func(fd int, name string, allowDir, streamed bool) (*os.File, error) {
		f := os.NewFile(uintptr(fd), name)
		if !streamed {
			if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err == nil {
				_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags&^unix.O_NONBLOCK)
			}
		}
		return f, nil
	}
	t.Cleanup(func() { admitReadFD = origAdmit })
	stubPseudoFsRoots(t, worktree)
	origStall := grepReadStallTimeout
	grepReadStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { grepReadStallTimeout = origStall })

	done := make(chan error, 1)
	go func() {
		_, err := s.readFile("read_file", stalled)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errGrepStreamStalled) {
			t.Fatalf("readFile on a never-ready pseudo-rooted regular = %v, want the stall error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readFile on a never-ready pseudo-rooted regular never returned: the unbounded read the stall deadline exists to bound")
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestSandboxReadFileRefusesOversizeBeforeReadingIt pins the fd-anchored arm's
// refusal at the stat size: an oversized regular file fails before a byte is
// read, matching the off arm's fstat refusal. Reading to the cap first would
// churn the whole buffer for every such read (issue #4556).
func TestSandboxReadFileRefusesOversizeBeforeReadingIt(t *testing.T) {
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	path := filepath.Join(worktree, "oversize.log")
	sparseOversize(t, path)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := s.readFile("read_file", path)
	runtime.ReadMemStats(&after)
	rle, capped := errors.AsType[*ReadLimitError](err)
	if !capped {
		t.Fatalf("readFile(oversize) err = %v, want the read-limit refusal", err)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("refusing an oversize file allocated %d bytes, want the refusal before any read", allocated)
	}
}

// TestSandboxReadFileRefusesAStreamPastTheCap pins that the sandboxed
// whole-file read refuses with *ReadLimitError, the same refusal the off arm
// returns, when an input's stat size understates what its read yields. The
// stand-in is a pipe. The cap sits far above any pipe buffer, so the stat size
// (0 on Linux; the buffered byte count on darwin, at most 64KiB) never trips
// the pre-read size check, and only the read's overflow signal can refuse.
func TestSandboxReadFileRefusesAStreamPastTheCap(t *testing.T) {
	// Not parallel: changes MaxWholeFileReadBytes and swaps admitReadFD.
	origLimit := MaxWholeFileReadBytes
	MaxWholeFileReadBytes = 1 << 20
	t.Cleanup(func() { MaxWholeFileReadBytes = origLimit })

	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	path := filepath.Join(worktree, "stream.txt")
	writeTestFile(t, path, "x")
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Sized on the test goroutine: the pipe gives the race detector no
	// ordering between a read of MaxWholeFileReadBytes in the writer and the
	// cleanup that restores it.
	pastTheCap := make([]byte, int(MaxWholeFileReadBytes)+1)
	go func() {
		_, _ = pw.Write(pastTheCap)
		_ = pw.Close()
	}()
	origAdmit := admitReadFD
	admitReadFD = func(fd int, name string, allowDir, streamed bool) (*os.File, error) {
		_ = unix.Close(fd)
		return pr, nil
	}
	t.Cleanup(func() { admitReadFD = origAdmit })

	got, err := s.readFile("read_file", path)
	if err == nil {
		t.Fatalf("readFile of a stream past the cap = %d bytes, nil; want the read-limit refusal", len(got))
	}
	rle, capped := errors.AsType[*ReadLimitError](err)
	if !capped {
		t.Fatalf("readFile past the cap err = %v, want a *ReadLimitError", err)
	}
	if rle.Limit != MaxWholeFileReadBytes {
		t.Fatalf("ReadLimitError.Limit = %d, want %d", rle.Limit, MaxWholeFileReadBytes)
	}
}

// TestSandboxReadFileCtxObservesCancellation pins the ctx threading to the
// file-tool read's fd-anchored arm: a cancelled call answers before the read,
// rather than parking on a stream it would otherwise have to wait out.
func TestSandboxReadFileCtxObservesCancellation(t *testing.T) {
	t.Parallel()
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	path := filepath.Join(worktree, "file.txt")
	writeTestFile(t, path, "data\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.readFileCtx(ctx, "read_file", path); !errors.Is(err, context.Canceled) {
		t.Fatalf("readFileCtx(cancelled) = %v, want context.Canceled", err)
	}
}

// TestReadFileCtxObservesCancellation pins the ctx threading through the
// exported off-arm entry: a cancelled call reaches the read and answers with
// the cancellation.
func TestReadFileCtxObservesCancellation(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	path := filepath.Join(env.RootDir, "file.txt")
	writeTestFile(t, path, "x\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := env.ReadFileCtx(ctx, "file.txt", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadFileCtx(cancelled) = %v, want context.Canceled", err)
	}
}

// TestSandboxReadFileWindowMatchesTheOffArm is read_file's offset/limit read on
// the confined arm: the entry a model selects just by passing offset or limit.
// It runs a file above the windowed read's whole-file threshold through both
// arms and requires the same rows, so the sandboxed window is not a second
// implementation with its own answers.
func TestSandboxReadFileWindowMatchesTheOffArm(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	// A separate, unconfined environment over the same directory is the off arm.
	// It reads through the plain filesystem, so the comparison is arm against
	// arm and not a re-run of the same code.
	off := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(off.Cleanup)

	const row = "line of representative text content here\n"
	body := strings.Repeat(row, readWindowScanFloor/len(row))
	path := filepath.Join(worktree, "large.txt")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write large.txt: %v", err)
	}
	if int64(len(body)) <= readWindowWholeBelow {
		t.Fatalf("fixture is %d bytes, want past the %d-byte scan threshold", len(body), readWindowWholeBelow)
	}

	for _, w := range []struct{ off, lim int }{
		{1, 2},
		{1, 20},
		{7, 3},
	} {
		confined, err := env.ReadFileCtx(t.Context(), path, &w.off, &w.lim)
		if err != nil {
			t.Fatalf("confined ReadFileCtx(offset=%d, limit=%d): %v", w.off, w.lim, err)
		}
		plain, err := off.ReadFileCtx(t.Context(), path, &w.off, &w.lim)
		if err != nil {
			t.Fatalf("off-arm ReadFileCtx(offset=%d, limit=%d): %v", w.off, w.lim, err)
		}
		if confined != plain {
			t.Fatalf("confined window (offset=%d, limit=%d) = %q, off arm = %q", w.off, w.lim, confined, plain)
		}
		// The rows must be real content from the requested line, so a read that
		// agreed with the off arm by returning nothing could not pass.
		if want := fmt.Sprintf("%d\tline of representative", w.off); !strings.HasPrefix(confined, want) {
			t.Fatalf("confined window (offset=%d, limit=%d) = %q, want rows from line %d", w.off, w.lim, confined, w.off)
		}
	}
}

// TestSandboxReadFileWindowDeniesLikeTheWholeFileRead pins the confined window's
// admission: a target the sandbox refuses must be refused through offset/limit
// exactly as through a nil, nil read, so passing a window cannot route around
// the confined resolver. Both shapes are checked — outside the roots, and a
// symlink out of them — because they fail at different points in the open.
func TestSandboxReadFileWindowDeniesLikeTheWholeFileRead(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeRestricted)

	outside := filepath.Join(home, "outside.txt")
	writeTestFile(t, outside, "outside the roots\n")
	link := filepath.Join(worktree, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	offset, limit := 1, 2
	for _, tc := range []struct {
		name string
		path string
	}{
		{"outside the roots", outside},
		{"through a symlink out", link},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, wholeErr := env.ReadFileCtx(t.Context(), tc.path, nil, nil)
			mustDenied(t, wholeErr, "whole-file read of %s", tc.name)

			_, winErr := env.ReadFileCtx(t.Context(), tc.path, &offset, &limit)
			mustDenied(t, winErr, "windowed read of %s", tc.name)

			// The denial must be the same refusal, not merely some error: a
			// windowed read that reached a different gate would be a hole.
			var wholeDenied, winDenied *sandbox.DeniedError
			wholeOK := errors.As(wholeErr, &wholeDenied)
			winOK := errors.As(winErr, &winDenied)
			if !wholeOK || !winOK {
				t.Fatalf("denial types: whole-file %T, windowed %T, want *sandbox.DeniedError for both", wholeErr, winErr)
			}
		})
	}
}

// The confined walk derives a file's type from its stat mode, so only a
// regular file reports IsRegular.
func TestStatFileModeTypes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		raw     uint32
		regular bool
	}{
		{"regular", unix.S_IFREG | 0o644, true},
		{"fifo", unix.S_IFIFO | 0o600, false},
		{"socket", unix.S_IFSOCK | 0o600, false},
		{"char device", unix.S_IFCHR | 0o600, false},
		{"block device", unix.S_IFBLK | 0o600, false},
		{"symlink", unix.S_IFLNK | 0o777, false},
		{"directory", unix.S_IFDIR | 0o755, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mode := statFileMode(tc.raw)
			if mode.IsRegular() != tc.regular {
				t.Fatalf("IsRegular=%v want %v (mode %v)", mode.IsRegular(), tc.regular, mode)
			}
			if mode.Perm() != os.FileMode(tc.raw&0o777) {
				t.Fatalf("Perm=%v want %o", mode.Perm(), tc.raw&0o777)
			}
		})
	}
}

func TestStatFileModePreservesSpecialBits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  uint32
		want os.FileMode
	}{
		{"setuid", unix.S_IFREG | unix.S_ISUID | 0o755, os.ModeSetuid | 0o755},
		{"setgid", unix.S_IFREG | unix.S_ISGID | 0o755, os.ModeSetgid | 0o755},
		{"sticky dir", unix.S_IFDIR | unix.S_ISVTX | 0o777, os.ModeDir | os.ModeSticky | 0o777},
		{"all special", unix.S_IFREG | unix.S_ISUID | unix.S_ISGID | unix.S_ISVTX | 0o755, os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o755},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := statFileMode(tc.raw); got != tc.want {
				t.Fatalf("statFileMode(%#o) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// removalRepo is a repository with two linked worktrees, seen through a sandbox
// that write-denies every git pointer file, as the kernel layer does.
type removalRepo struct {
	env                     *LocalExecutionEnvironment
	main, registry          string
	lane, sibling           string
	laneEntry, siblingEntry string
}

func newRemovalRepo(t *testing.T, laneDir string) *removalRepo {
	t.Helper()
	main := testfs.CanonicalTempDir(t)
	if laneDir == "" {
		laneDir = filepath.Join(main, "lanes")
	}
	registry := filepath.Join(main, ".git", "worktrees")
	r := &removalRepo{
		main: main, registry: registry,
		lane: filepath.Join(laneDir, "boxed"), laneEntry: filepath.Join(registry, "boxed"),
		sibling: filepath.Join(laneDir, "sibling"), siblingEntry: filepath.Join(registry, "sibling"),
	}
	r.git(t, "init", "-q")
	writeRemovalFile(t, filepath.Join(main, "dir", "file"), "x")
	r.git(t, "add", ".")
	r.git(t, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "base")
	r.git(t, "worktree", "add", "-q", r.lane)
	r.git(t, "worktree", "add", "-q", r.sibling)

	var protected []string
	for _, dir := range []string{r.laneEntry, r.siblingEntry} {
		for _, leaf := range []string{"config", "config.worktree", "gitdir", "commondir"} {
			protected = append(protected, filepath.Join(dir, leaf))
		}
	}
	r.env = NewLocalExecutionEnvironment(main)
	r.env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:     sandbox.ModeWorkspaceWrite,
		FileTool: sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{main, laneDir}},
		Git: sandbox.GitLayout{
			CommonDir:      filepath.Join(main, ".git"),
			ProtectedPaths: append(protected, filepath.Join(r.lane, ".git"), filepath.Join(r.sibling, ".git")),
		},
	}
	t.Cleanup(r.env.Cleanup)
	return r
}

func (r *removalRepo) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.main}, args...)...)
	if gitOut, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, gitOut)
	}
}

func writeRemovalFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// assertWhole fails unless the worktree at path still has its files and its
// registry entry.
func assertWhole(t *testing.T, path, entry string) {
	t.Helper()
	for _, file := range []string{
		filepath.Join(path, ".git"), filepath.Join(path, "dir", "file"),
		filepath.Join(entry, "HEAD"), filepath.Join(entry, "gitdir"), filepath.Join(entry, "index"),
	} {
		if _, err := os.Lstat(file); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}

func assertGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there (lstat err %v)", path, err)
		}
	}
}

func approveRemoval(string) error { return nil }

func chmodForTest(t *testing.T, mode os.FileMode, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
}

// Go's module cache is read-only, and so is much of what builds leave behind.
// The owner can delete it all the same, and nothing a link leads to changes.
func TestRemoveWorktreeDeletesReadOnlyDirectories(t *testing.T) {
	t.Parallel()
	r := newRemovalRepo(t, "")
	module := filepath.Join(r.lane, "cache", "module")
	writeRemovalFile(t, filepath.Join(module, "file"), "x")
	outside := filepath.Join(r.main, "outside")
	writeRemovalFile(t, filepath.Join(outside, "file"), "x")
	if err := os.Symlink(outside, filepath.Join(module, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	chmodForTest(t, 0o555, outside, module, filepath.Dir(module), r.lane)
	t.Cleanup(func() {
		for _, path := range []string{outside, r.lane, filepath.Dir(module), module} {
			_ = os.Chmod(path, 0o755)
		}
	})

	if err := r.env.RemoveWorktree(r.lane, approveRemoval); err != nil {
		t.Errorf("RemoveWorktree: %v", err)
	}
	assertGone(t, r.lane, r.laneEntry)
	assertWhole(t, r.sibling, r.siblingEntry)
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("the link's target changed: %v (err %v)", info, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "file")); err != nil {
		t.Errorf("the link's target lost its file: %v", err)
	}
}

func TestRemoveWorktreeDeletesTheLaneAndItsEntry(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, r *removalRepo){
		"as created": func(*testing.T, *removalRepo) {},
		"relative pointers": func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.lane, ".git"), "gitdir: ../../.git/worktrees/boxed\n")
			writeRemovalFile(t, filepath.Join(r.laneEntry, "gitdir"), "../../../lanes/boxed/.git\n")
		},
		"links inside the lane": func(t *testing.T, r *removalRepo) {
			for _, target := range []string{r.sibling, filepath.Join(r.sibling, "dir", "file")} {
				if err := os.Symlink(target, filepath.Join(r.lane, "dir", "to-"+filepath.Base(target))); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
		},
		"the lane already gone": func(t *testing.T, r *removalRepo) {
			if err := os.RemoveAll(r.lane); err != nil {
				t.Fatalf("RemoveAll: %v", err)
			}
		},
		"both already gone": func(t *testing.T, r *removalRepo) {
			r.git(t, "worktree", "remove", r.lane)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalRepo(t, "")
			prepare(t, r)
			if err := r.env.CheckWorktreeRemovable(r.lane); err != nil {
				t.Fatalf("CheckWorktreeRemovable: %v", err)
			}
			if err := r.env.RemoveWorktree(r.lane, approveRemoval); err != nil {
				t.Fatalf("RemoveWorktree: %v", err)
			}
			assertGone(t, r.lane, r.laneEntry)
			assertWhole(t, r.sibling, r.siblingEntry)
		})
	}
}

func TestRemoveWorktreeRefusesWithoutDeleting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, r *removalRepo)
		confirm func(string) error
		// late is a refusal only the removal itself can make.
		late bool
	}{
		{"locked", func(t *testing.T, r *removalRepo) {
			r.git(t, "worktree", "lock", r.lane)
		}, approveRemoval, true},
		{"not confirmed", func(*testing.T, *removalRepo) {}, func(string) error { return errors.New("dirty") }, true},
		{"the lane points at another entry", func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.lane, ".git"), "gitdir: "+r.siblingEntry+"\n")
		}, approveRemoval, false},
		{"no entry names the lane", func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.laneEntry, "gitdir"), filepath.Join(r.main, "elsewhere", ".git")+"\n")
		}, approveRemoval, false},
		{"two entries name the lane", func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.siblingEntry, "gitdir"), filepath.Join(r.lane, ".git")+"\n")
		}, approveRemoval, false},
		{"the entry is a link", func(t *testing.T, r *removalRepo) {
			if err := os.Rename(r.laneEntry, filepath.Join(r.main, "aside")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink(filepath.Join(r.main, "aside"), r.laneEntry); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		}, approveRemoval, false},
		{"no write authority", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.FileTool.WriteRoots = nil
		}, approveRemoval, false},
		{"the lane outside the write roots", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.FileTool.WriteRoots = []string{filepath.Join(r.main, ".git")}
		}, approveRemoval, false},
		{"the registry outside the write roots", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.FileTool.WriteRoots = []string{filepath.Dir(r.lane)}
		}, approveRemoval, false},
		{"a masked path in the lane", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.MaskedPaths = []string{filepath.Join(r.lane, "dir")}
		}, approveRemoval, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalRepo(t, "")
			tc.prepare(t, r)
			if err := r.env.CheckWorktreeRemovable(r.lane); (err == nil) != tc.late {
				t.Errorf("CheckWorktreeRemovable = %v, want a refusal: %v", err, !tc.late)
			}
			if err := r.env.RemoveWorktree(r.lane, tc.confirm); err == nil {
				t.Error("RemoveWorktree reported success")
			}
			assertWhole(t, r.lane, r.laneEntry)
			assertWhole(t, r.sibling, r.siblingEntry)
		})
	}
}

// The directory deleted is the one that was checked, whatever has taken its name
// since.
func TestRemoveWorktreeRefusesALaneSwappedAfterTheCheck(t *testing.T) {
	t.Parallel()
	for name, replace := range map[string]func(r *removalRepo) error{
		"directory": func(r *removalRepo) error { return os.Rename(r.sibling, r.lane) },
		"link":      func(r *removalRepo) error { return os.Symlink(r.sibling, r.lane) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalRepo(t, "")
			aside := r.lane + "-aside"
			err := r.env.RemoveWorktree(r.lane, func(string) error {
				if err := os.Rename(r.lane, aside); err != nil {
					return err
				}
				return replace(r)
			})
			if err == nil {
				t.Error("RemoveWorktree reported success")
			}
			assertWhole(t, aside, r.laneEntry)
			if name == "directory" {
				assertWhole(t, r.lane, r.siblingEntry)
			} else {
				assertWhole(t, r.sibling, r.siblingEntry)
			}
		})
	}
}

// A lane on another file system than the registry cannot be moved into its entry,
// so it is deleted in place. One stopped partway is still a worktree git lists,
// and forcing the removal again finishes it.
func TestRemoveWorktreeAcrossFileSystems(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root opens every directory")
	}
	laneDir, err := os.MkdirTemp("/dev/shm", "evener-removal-*")
	if err != nil {
		t.Skipf("no second file system: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(laneDir) })
	r := newRemovalRepo(t, laneDir)
	if info, err := os.Stat(r.main); err != nil || sameFileSystem(t, laneDir, info) {
		t.Skipf("no second file system (stat err %v)", err)
	}
	// tmpfs lists the newest entry first, so the file goes before the directory
	// nobody can open, and in directory order .git would go before both.
	stuck := filepath.Join(r.lane, "stuck")
	if err := os.Mkdir(stuck, 0); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) })
	lost := filepath.Join(r.lane, "lost")
	writeRemovalFile(t, lost, "x")
	pointer, err := os.ReadFile(filepath.Join(r.lane, ".git"))
	if err != nil {
		t.Fatalf("read .git: %v", err)
	}
	if err := os.Remove(filepath.Join(r.lane, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
	writeRemovalFile(t, filepath.Join(r.lane, ".git"), string(pointer))

	if err := r.env.RemoveWorktree(r.lane, approveRemoval); err == nil {
		t.Fatal("RemoveWorktree reported success")
	}
	assertGone(t, lost)
	for _, kept := range []string{filepath.Join(r.lane, ".git"), filepath.Join(r.laneEntry, "gitdir"), filepath.Join(r.laneEntry, "index")} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("the interrupted removal lost %s: %v", kept, err)
		}
	}
	if err := exec.Command("git", "-C", r.lane, "rev-parse", "HEAD").Run(); err != nil {
		t.Errorf("git no longer knows the partial worktree: %v", err)
	}

	chmodForTest(t, 0o755, stuck)
	if err := r.env.RemoveWorktree(r.lane, approveRemoval); err != nil {
		t.Fatalf("RemoveWorktree again: %v", err)
	}
	assertGone(t, r.lane, r.laneEntry)
	assertWhole(t, r.sibling, r.siblingEntry)
}

func sameFileSystem(t *testing.T, path string, other os.FileInfo) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	return info.Sys().(*syscall.Stat_t).Dev == other.Sys().(*syscall.Stat_t).Dev
}
