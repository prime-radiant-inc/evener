package execenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// BenchmarkGitStatusShellWrapper and BenchmarkGitStatusDirectExec run the
// identical git command ("status --porcelain") against the identical real repo
// through the same execPreparedCommand plumbing. The pair was added to measure
// RunGit's direct-exec path (Argv(), one fork, no shell in between) against the
// platform shell every git invocation used to go through. ExecCommand now takes
// the same argv route for a metacharacter-free word list (#6447), so the first
// benchmark now measures the production entry point on its fast path; the
// forced-wrapper comparison lives in git_exec_bench_test.go's
// BenchmarkArgvFastPath pair.
func BenchmarkGitStatusShellWrapper(b *testing.B) {
	dir := b.TempDir()
	gitInitBench(b, dir)
	env := NewLocalExecutionEnvironment(dir)
	ctx := context.Background()
	for b.Loop() {
		res, err := env.ExecCommand(ctx, "git status --porcelain", 5000, dir, nil)
		if err != nil || res.ExitCode != 0 {
			b.Fatalf("ExecCommand: err=%v res=%+v", err, res)
		}
	}
}

func BenchmarkGitStatusDirectExec(b *testing.B) {
	dir := b.TempDir()
	gitInitBench(b, dir)
	env := NewLocalExecutionEnvironment(dir)
	ctx := context.Background()
	for b.Loop() {
		res, err := env.ExecArgv(ctx, "git", []string{"status", "--porcelain"}, 5000, dir, nil)
		if err != nil || res.ExitCode != 0 {
			b.Fatalf("ExecArgv: err=%v res=%+v", err, res)
		}
	}
}

func gitInitBench(b *testing.B, dir string) {
	b.Helper()
	if _, err := execLookPath("git"); err != nil {
		b.Skip("git not available")
	}
	cmd := execCommandContext(context.Background(), "git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git init: %v\n%s", err, out)
	}
}

// BenchmarkArgvFastPathShellWrapper and BenchmarkArgvFastPathDirectExec measure
// the fork #6447 removes from every shell tool call whose command is a bare word
// list. Both run the same simple command against the same real repository
// through the same execPreparedCommand plumbing; the wrapper arm forces the
// `bash -o pipefail -c` runtime the exec path used to build unconditionally,
// and the direct arm hands the identical words to the same runtime type as argv.
// That isolates the shell fork: the production choice between them is
// commandRuntimeForCommand's, pinned by TestExecCommandChoosesTheRuntimeByCommandString.
// The direct arm pays one extra PATH resolution (launchExecutable resolves a bare
// name, where the wrapper arm's /bin/bash needs none), so it is measured against
// a handicap, not a favour.
func BenchmarkArgvFastPathShellWrapper(b *testing.B) {
	env, dir := newArgvBenchEnv(b)
	ctx := context.Background()
	for b.Loop() {
		res, err := env.execPreparedCommand(ctx, env.commands().Shell("git status --porcelain"), 5000, dir, nil)
		if err != nil || res.ExitCode != 0 {
			b.Fatalf("shell runtime: err=%v res=%+v", err, res)
		}
	}
}

func BenchmarkArgvFastPathDirectExec(b *testing.B) {
	env, dir := newArgvBenchEnv(b)
	ctx := context.Background()
	for b.Loop() {
		res, err := env.execPreparedCommand(ctx, env.commands().Argv("git", "status", "--porcelain"), 5000, dir, nil)
		if err != nil || res.ExitCode != 0 {
			b.Fatalf("argv runtime: err=%v res=%+v", err, res)
		}
	}
}

func newArgvBenchEnv(b *testing.B) (*LocalExecutionEnvironment, string) {
	b.Helper()
	dir := b.TempDir()
	gitInitBench(b, dir)
	env := NewLocalExecutionEnvironment(dir)
	b.Cleanup(env.Cleanup)
	return env, dir
}

// BenchmarkArgvFastPathTrivialShellWrapper and its DirectExec twin isolate the
// fork itself. Nothing in the command's own work competes with it: /bin/true
// costs one exec, so the difference between the pair is the extra
// `bash -o pipefail -c` fork and exit the fast path removes. This pair stays
// readable on a loaded host, where a command with real work (git status) buries
// the delta in scheduler noise.
func BenchmarkArgvFastPathTrivialShellWrapper(b *testing.B) {
	benchTrivial(b, true)
}

func BenchmarkArgvFastPathTrivialDirectExec(b *testing.B) {
	benchTrivial(b, false)
}

func benchTrivial(b *testing.B, shell bool) {
	b.Helper()
	if runtimeGOOS == "windows" {
		b.Skip("POSIX fork comparison only")
	}
	// Resolve once, so both arms compare one exec with and without the bash
	// wrapper. /bin/true does not exist on macOS, where it is /usr/bin/true.
	program, err := exec.LookPath("true")
	if err != nil {
		b.Skip("true not available")
	}
	dir := b.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	b.Cleanup(env.Cleanup)
	ctx := context.Background()
	for b.Loop() {
		var res ExecResult
		var runErr error
		if shell {
			res, runErr = env.execPreparedCommand(ctx, env.commands().Shell(program), 5000, dir, nil)
		} else {
			res, runErr = env.execPreparedCommand(ctx, env.commands().Argv(program), 5000, dir, nil)
		}
		err = runErr
		if err != nil || res.ExitCode != 0 {
			b.Fatalf("trivial command: err=%v res=%+v", err, res)
		}
	}
}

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

// These benchmarks price one spawn's environment derivation against the spawn
// itself. The derived parts are launchEnv (commandEnvironment plus the virtualenv
// PATH injection) and findExecutable; the comparison points are whole spawns
// through the same environment — a bare one, and a ripgrep search.
//
// The comparison is the point: a derivation cost is only worth caching, with the
// invalidation that cache needs, if it is a material share of the spawn it
// precedes. A cached derivation is bounded below by copying the cached entries,
// so BenchmarkLaunchEnvCacheFloor prices the whole prize.
//
// The derived benchmarks run against the PRODUCTION environment source — no seam
// supplies the inherited entries — so the process environment is itself the
// input. Each of them therefore fixes and restores the process environment first
// (benchFixProcessEnv), which keeps the measured width at benchEnvWidth instead
// of whatever ambient width the host happens to have. The PATH-level lookups in
// the search benchmarks are real: PATH names directories this benchmark owns.

// benchEnvWidth and benchPathWidth are the sizes every benchmark here fixes:
// this machine's process environment carries 63 entries and PATH 20 directories.
const (
	benchEnvWidth  = 63
	benchPathWidth = 20
)

// benchFixProcessEnv replaces the process environment with exactly benchEnvWidth
// entries — PATH set to pathValue, HOME set to a directory this benchmark owns,
// then synthetic names — and restores the original on cleanup. It is what makes
// commandEnvironment's os.Environ() read a controlled input rather than an
// ambient one, and it is the only reason these benchmarks do not depend on the
// host's environment width.
//
// It manipulates the process environment directly instead of through b.Setenv
// because b.Setenv can only add entries, never fix the total width.
func benchFixProcessEnv(b *testing.B, pathValue string) {
	b.Helper()
	saved := os.Environ()
	// HOME points inside this benchmark's scratch so anything that consults it
	// stays out of the machine's real home.
	home := b.TempDir()
	controlled := make([]string, 0, benchEnvWidth)
	controlled = append(controlled, "PATH="+pathValue, "HOME="+home)
	for i := 2; i < benchEnvWidth; i++ {
		controlled = append(controlled, fmt.Sprintf("EVENER_BENCH_VAR_%02d=value-%02d", i, i))
	}
	applyProcessEnv(controlled)
	b.Cleanup(func() { applyProcessEnv(saved) })
}

// applyProcessEnv makes env exactly the process environment.
func applyProcessEnv(env []string) {
	os.Clearenv()
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			_ = os.Setenv(k, v)
		}
	}
}

// benchPathDirs makes benchPathWidth empty directories this benchmark owns and
// returns them joined as a PATH value. None holds an executable, so a lookup
// against it MISSES for real, through the production resolver.
func benchPathDirs(b *testing.B) (dirs []string, pathValue string) {
	b.Helper()
	base := b.TempDir()
	dirs = make([]string, 0, benchPathWidth)
	for i := range benchPathWidth {
		dir := filepath.Join(base, fmt.Sprintf("path%02d", i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	return dirs, strings.Join(dirs, string(os.PathListSeparator))
}

// benchSpawnEnv returns an environment rooted at a fresh temp dir whose PATH is
// benchPathWidth empty directories, with the process environment fixed to
// benchEnvWidth entries and the scratch and temp directory confined to this
// benchmark's tmpdir. It returns the env and those PATH directories so a caller
// can drop a fixture executable among them.
func benchSpawnEnv(b *testing.B) (*LocalExecutionEnvironment, []string) {
	b.Helper()
	dirs, pathValue := benchPathDirs(b)
	benchFixProcessEnv(b, pathValue)

	root := b.TempDir()
	env := NewLocalExecutionEnvironment(root)
	benchConfineScratch(b, env)
	// Provision the lazy per-session scratch and temp directory before the loop:
	// both are minted once per environment, so measuring them would price first
	// use rather than a spawn.
	_ = env.commandEnvironment(nil)
	return env, dirs
}

// benchConfineScratch confines everything env mints below the benchmark's own
// tmpdir: its sandbox scratch, and the world-usable temp base that the session
// temp directory is created under. A benchmark may not read or litter the
// machine's real temp, and a spawn or search that mints a temp directory would
// otherwise leave one there. Every benchmark that constructs an environment
// calls this, not only the ones routed through benchSpawnEnv.
func benchConfineScratch(b *testing.B, env *LocalExecutionEnvironment) {
	b.Helper()
	env.sandboxTmpBase = b.TempDir()
	worldBase := openTempBase(b, filepath.Join(b.TempDir(), "host-temp"))
	b.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{worldBase}))
	b.Cleanup(env.Cleanup)
}

// BenchmarkLaunchEnv prices the whole environment a spawn hands its child: the
// snapshot of the process environment, the filtered base, the caller's overlay,
// and the virtualenv PATH injection. Compare with BenchmarkExecArgvSpawn, which
// pays this cost.
func BenchmarkLaunchEnv(b *testing.B) {
	env, _ := benchSpawnEnv(b)
	root := env.RootDir
	b.ReportAllocs()
	for b.Loop() {
		_ = env.launchEnv(root, map[string]string{"EVENER_CALLER": "1"})
	}
}

// BenchmarkCommandEnvironment prices the filtered environment alone, without
// the virtualenv PATH injection launchEnv adds. The snapshot IS included:
// commandEnvironment calls os.Environ itself, so subtracting this from
// BenchmarkLaunchEnv isolates the injection rather than the snapshot.
// BenchmarkOsEnviron prices the snapshot on its own.
func BenchmarkCommandEnvironment(b *testing.B) {
	env, _ := benchSpawnEnv(b)
	b.ReportAllocs()
	for b.Loop() {
		_ = env.commandEnvironment(map[string]string{"EVENER_CALLER": "1"})
	}
}

// BenchmarkOsEnviron prices the ambient environment snapshot alone, at the fixed
// benchEnvWidth: the read commandEnvironment performs before filtering. It is
// the part of BenchmarkLaunchEnv that a cache of the derived base would also
// avoid, so it sets the floor under any saving.
func BenchmarkOsEnviron(b *testing.B) {
	_, pathValue := benchPathDirs(b)
	benchFixProcessEnv(b, pathValue)
	b.ReportAllocs()
	for b.Loop() {
		_ = os.Environ()
	}
}

// BenchmarkFindExecutable prices ripgrep's PATH resolution on both branches: a
// hit on the first PATH directory, and a miss that stats every directory — the
// shapes a search hits depending on whether ripgrep is installed. These divide
// into BenchmarkRipgrepSearch, a search that spawns, and
// BenchmarkNativeWalkSearch, a search that does not.
func BenchmarkFindExecutable(b *testing.B) {
	b.Run("present", func(b *testing.B) {
		env, pathDirs := benchSpawnEnv(b)
		if err := os.WriteFile(filepath.Join(pathDirs[0], "rg"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if _, err := env.findExecutable("rg"); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("absent", func(b *testing.B) {
		env, _ := benchSpawnEnv(b)
		b.ReportAllocs()
		for b.Loop() {
			if _, err := env.findExecutable("rg"); err == nil {
				b.Fatal("rg resolved although no PATH directory holds it")
			}
		}
	})
}

// BenchmarkExecArgvSpawn prices a whole spawn whose environment is rebuilt from
// scratch. It is the comparison point for every derivation benchmark here: the
// difference between it and one of them is what a cache could buy.
func BenchmarkExecArgvSpawn(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("the fixture is a POSIX shell script")
	}
	env, pathDirs := benchSpawnEnv(b)
	root := env.RootDir
	if err := os.WriteFile(filepath.Join(pathDirs[0], "bench-true"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		res, err := env.ExecArgv(ctx, "bench-true", nil, 10_000, root, nil)
		if err != nil || res.ExitCode != 0 {
			b.Fatalf("ExecArgv: err=%v res=%+v", err, res)
		}
	}
}

// benchSearchTree writes a small Go tree with one match and returns its root, so
// a search benchmark prices the walk and the lookup against the directory it
// actually searches.
func benchSearchTree(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	for i := range 20 {
		body := "func placeholder() {}\n"
		if i == 0 {
			body = "func benchmarkneedle() {}\n"
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file%02d.go", i)), []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	return root
}

// BenchmarkRipgrepSearch prices the ripgrep path end to end: a grep that
// resolves ripgrep and then spawns it twice (the search and the oversize
// listing). Resolution happens inside the timed call, so this is the number that
// sets how much of a real ripgrep search derivation is.
//
// The benchmark skips when ripgrep is absent: Grep falls back to the native Go
// walk in that case, and reporting that duration as a two-spawn search would
// price the wrong code path.
func BenchmarkRipgrepSearch(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("the fixture is a POSIX tree searched by ripgrep")
	}
	// The controlled environment pins PATH to directories this benchmark owns, so
	// spot the real ripgrep first and keep its directory on a PATH of the same
	// width: the search resolves a REAL ripgrep, and the environment stays fixed.
	resolved, err := execLookPath("rg")
	if err != nil {
		b.Skip("ripgrep is not installed, so Grep would take the native walk this name does not price")
	}
	dirs, pathValue := benchPathDirs(b)
	if err := os.Symlink(resolved, filepath.Join(dirs[0], "rg")); err != nil {
		b.Fatal(err)
	}
	benchFixProcessEnv(b, pathValue)

	root := benchSearchTree(b)
	env := NewLocalExecutionEnvironment(root)
	benchConfineScratch(b, env)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := env.Grep(ctx, "benchmarkneedle", root, "", false, 10, "content"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkNativeWalkSearch prices the one shape where findExecutable's PATH
// miss is not dwarfed by a spawn: an rg-absent host falls back to the native Go
// walk, so the whole call is the failed lookup plus an in-process scan. It is
// the strongest case for caching a resolved path, so the comparison against
// BenchmarkExecArgvSpawn is made here rather than assumed.
//
// The miss is a REAL one: PATH names empty directories this benchmark owns and no
// lookup seam is set, so Grep runs the production resolver and pays its stat over
// every directory inside the timed call.
func BenchmarkNativeWalkSearch(b *testing.B) {
	root := benchSearchTree(b)
	_, pathValue := benchPathDirs(b)
	benchFixProcessEnv(b, pathValue)
	env := NewLocalExecutionEnvironment(root)
	benchConfineScratch(b, env)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := env.Grep(ctx, "benchmarkneedle", root, "", false, 10, "content"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkLaunchEnvCacheFloor is the absolute lower bound a per-environment
// cache could reach: clone the already-derived environment and append one
// caller entry, with no snapshot, no filtering, no caller-override pass, and no
// virtualenv scan at all. No real cache can beat this shape, because the
// caller's overrides and the virtualenv additions change per invocation and must
// stay per call, so it prices the whole prize; comparing it with
// BenchmarkLaunchEnv prices the ceiling on what a cache could save.
func BenchmarkLaunchEnvCacheFloor(b *testing.B) {
	env, _ := benchSpawnEnv(b)
	base := env.commandEnvironment(nil)
	extra := map[string]string{"EVENER_CALLER": "1"}
	b.ReportAllocs()
	for b.Loop() {
		out := slices.Clone(base)
		for k, v := range extra {
			out = append(out, k+"="+v)
		}
	}
}

// BenchmarkReadFileSmallWindowLargeFile measures read_file asking for 20 lines
// from a large text file, both near the top and near EOF. It exists to size the
// cost the issue describes: the whole file is read and normalized before the
// window is extracted.
func BenchmarkReadFileSmallWindowLargeFile(b *testing.B) {
	dir := b.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	var sb strings.Builder
	for i := 0; sb.Len() < 8<<20; i++ {
		sb.WriteString("line of representative text content here\n")
	}
	path := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		b.Fatalf("write: %v", err)
	}
	totalLines := strings.Count(sb.String(), "\n")
	one, twenty := 1, 20
	nearEOF := totalLines - 25
	for _, c := range []struct {
		name   string
		offset int
	}{{"top", one}, {"nearEOF", nearEOF}} {
		b.Run(c.name, func(b *testing.B) {
			b.ResetTimer()
			b.ReportAllocs()
			for range b.N {
				if _, err := env.ReadFile(path, &c.offset, &twenty); err != nil {
					b.Fatalf("ReadFile: %v", err)
				}
			}
		})
	}
}

// BenchmarkNumberLinesSmallWindowLargeText isolates the line-numbering and
// normalization cost from the file read, to show which half of the read_file
// cost the window extraction actually owns.
func BenchmarkNumberLinesSmallWindowLargeText(b *testing.B) {
	var sb strings.Builder
	for i := 0; sb.Len() < 8<<20; i++ {
		sb.WriteString("line of representative text content here\n")
	}
	text := sb.String()
	one, twenty := 1, 20
	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(text)))
	for range b.N {
		if out := NumberLines(text, &one, &twenty); out == "" {
			b.Fatal("empty window")
		}
	}
}

// BenchmarkRgCaptureOversizedStream measures the capture's per-byte cost
// floor: an oversized stream fills the head and then scrolls the rolling
// window, and both paths run the framing tracker over every byte they see.
// The tracker, not the copying, is the per-byte work this benchmark watches.
func BenchmarkRgCaptureOversizedStream(b *testing.B) {
	b.Run("content", func(b *testing.B) { benchmarkRgCaptureStream(b, false) })
	b.Run("files-only", func(b *testing.B) { benchmarkRgCaptureStream(b, true) })
}

func benchmarkRgCaptureStream(b *testing.B, filesOnly bool) {
	b.Helper()
	const dir = "/base"
	var stream bytes.Buffer
	for i := 0; stream.Len() < 4<<20; i++ {
		path := fmt.Sprintf("%s/src/pkg%03d/f%06d.txt", dir, i%8, i)
		if filesOnly {
			fmt.Fprintf(&stream, "%s\x00", path)
			continue
		}
		fmt.Fprintf(&stream, "%s\x00%d:%s\n", path, i%997, strings.Repeat("n", 80))
	}
	raw := stream.Bytes()
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		c := newRgCapture(dir, filesOnly, 1<<20)
		for i := 0; i < len(raw); i += 64 << 10 {
			_, _ = c.Write(raw[i:min(i+64<<10, len(raw))])
		}
		_ = c.view(filesOnly)
	}
}

// BenchmarkGrepRipgrepLargeMatchStream measures a real ripgrep directory
// search whose total match stream is past grepRetainedBytes while every file
// stays below grepMaxFileBytes, so it takes the rg/rgCapture arm and stops rg
// once the retained cap and tail window have arrived. Run with:
//
//	go test ./agent/execenv -run '^$' -bench '^BenchmarkGrepRipgrepLargeMatchStream$' -benchtime=3x
func BenchmarkGrepRipgrepLargeMatchStream(b *testing.B) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		b.Skip("ripgrep unavailable")
	}
	dir := b.TempDir()
	line := "needle " + strings.Repeat("x", 40) + "\n"
	block := bytes.Repeat([]byte(line), 100_000)
	if len(block) >= grepMaxFileBytes {
		b.Fatalf("benchmark file is %d bytes, want below the %d-byte cap", len(block), grepMaxFileBytes)
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("matches%d.txt", i)), block, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(dir)
	b.Cleanup(env.Cleanup)
	env.EnvPolicy = EnvPolicyNone
	env.lookPath = func(string) (string, error) { return rg, nil }

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := env.Grep(context.Background(), "needle", dir, "", false, 100, "content"); err != nil {
			b.Fatal(err)
		}
	}
}
