package evener_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

// newScopedLintRepo is a two-module workspace on a branch at origin/main,
// holding the real scripts and a recorder in place of golangci-lint: what is
// under test is which packages real git and go select, not the linter.
func newScopedLintRepo(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"bash", "git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH: %v", tool, err)
		}
	}
	self, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Not canonicalized: a root reached through a symlink must work too.
	repo := t.TempDir()
	copyRepositoryFile(t, self, repo, "scripts/gate/golangci-lint-scoped.sh", 0o755)
	copyRepositoryFile(t, self, repo, "scripts/lib/changed-files.sh", 0o755)
	copyRepositoryFile(t, self, repo, "scripts/lib/golangci-lint-serial.sh", 0o755)
	writeTestFile(t, filepath.Join(repo, "bin", "golangci-lint"),
		[]byte("#!/bin/sh\necho \"RUN $*\"\necho \"ENV $TMPDIR $GOTMPDIR\"\n"), 0o755)
	for name, body := range map[string]string{
		"go.work":              "go 1.21\n\nuse (\n\t.\n\t./sub\n)\n",
		"go.mod":               "module example.com/root\n\ngo 1.21\n",
		"sub/go.mod":           "module example.com/sub\n\ngo 1.21\n",
		"root.go":              "package root\n",
		"wire/wire.go":         "package wire\n",
		"plain/plain.go":       "package plain\n",
		"gone/gone.go":         "package gone\n",
		"sub/deep/deep.go":     "package deep\n",
		"wire/testdata/x/x.go": "package x\n",
		".gitignore":           "/bin/\n/cache/\n",
	} {
		writeTestFile(t, filepath.Join(repo, name), []byte(body), 0o644)
	}
	gittest.Run(t, repo, "init", "-q")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "baseline")
	gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	return repo
}

// lintScript is one of the fixture's scripts, found and run as Make would.
func lintScript(repo, script string, args ...string) *exec.Cmd {
	cmd := exec.Command(script, args...)
	cmd.Dir = repo
	cmd.Env = append(gittest.Env(), "PWD="+repo, "PATH="+filepath.Join(repo, "bin")+":"+os.Getenv("PATH"),
		"XDG_CACHE_HOME="+filepath.Join(repo, "cache"), "GOWORK=", "GOFLAGS=", "GOTMPDIR=")
	return cmd
}

// runScopedLint returns the arguments of each golangci-lint run.
func runScopedLint(t *testing.T, repo string, args ...string) (runs []string, output string, err error) {
	t.Helper()
	out, err := lintScript(repo, "scripts/gate/golangci-lint-scoped.sh", args...).CombinedOutput()
	for line := range strings.Lines(string(out)) {
		if run, ok := strings.CutPrefix(line, "RUN run --allow-serial-runners "); ok {
			runs = append(runs, strings.TrimSpace(run))
		}
	}
	return runs, string(out), err
}

func TestTaggedLintSelectsPackagesWithTaggedStructTags(t *testing.T) {
	t.Parallel()
	const field = "type T struct {\n\tA string `json:\"a\"`\n}\n"
	repo := newScopedLintRepo(t)
	args := []string{"tagged", "eval", "./...", "./sub/..."}

	// Each of these has only one of the two marks, or a longer tag's name.
	for name, body := range map[string]string{
		"plain/tags.go":    "package plain\n\n" + field,
		"plain/eval.go":    "//go:build eval\n\npackage plain\n",
		"plain/evalish.go": "//go:build evaluate\n\npackage plain\n\n" + field,
	} {
		writeTestFile(t, filepath.Join(repo, name), []byte(body), 0o644)
	}
	runs, out, err := runScopedLint(t, repo, args...)
	if err != nil || len(runs) != 0 {
		t.Fatalf("runs = %q, err = %v; want a pass without a run\n%s", runs, err, out)
	}

	writeTestFile(t, filepath.Join(repo, "wire", "tagged.go"), []byte("//go:build eval\n\npackage wire\n\n"+field), 0o644)
	writeTestFile(t, filepath.Join(repo, "sub", "deep", "tagged.go"),
		[]byte("//go:build (linux || darwin) && eval\n\npackage deep\n\n"+field), 0o644)
	runs, out, err = runScopedLint(t, repo, args...)
	want := []string{"--build-tags eval --enable-only tagliatelle ./wire ./sub/deep"}
	if err != nil || !slices.Equal(runs, want) {
		t.Fatalf("runs = %q, err = %v; want %q\n%s", runs, err, want, out)
	}

	if runs, out, err = runScopedLint(t, repo, "tagged", "eval", "./missing/..."); err == nil {
		t.Fatalf("runs = %q; a failed package listing must fail the lint\n%s", runs, out)
	}
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	if runs, out, err = runScopedLint(t, repo, args...); err == nil {
		t.Fatalf("runs = %q; a failed search must fail the lint\n%s", runs, out)
	}
}

// The parts together lint exactly the workspace's packages, each once, with the
// configs the whole sweep gives them, and a package tree the parts no longer
// fit fails the lint instead of leaving packages out.
func TestLintPartsHoldEveryPackageOnce(t *testing.T) {
	t.Parallel()
	repo := newScopedLintRepo(t)
	for name, body := range map[string]string{
		"agent/agent.go":                     "package agent\n",
		"agent/events/events.go":             "package events\n",
		"cmd/evener-hub/main.go":             "package main\n\nfunc main() {}\n",
		"cmd/evener-hub/internal/core/c.go":  "package core\n",
		"cmd/evener-hubless/main.go":         "package main\n\nfunc main() {}\n",
		"cmd/evener-hub/onlytests/x_test.go": "package onlytests\n",
	} {
		writeTestFile(t, filepath.Join(repo, name), []byte(body), 0o644)
	}
	const whole, appwire = "./... ./sub/...", "./wire ./agent ./cmd/evener-hub"
	const wireConfig = "--config .golangci-appwire.yml "
	for part, want := range map[string][]string{
		"agent": {"./agent", wireConfig + "./agent"},
		"hub":   {"./cmd/evener-hub ./cmd/evener-hub/internal/core ./cmd/evener-hub/onlytests", wireConfig + "./cmd/evener-hub"},
		"rest":  {"./. ./agent/events ./cmd/evener-hubless ./gone ./plain ./wire ./sub/deep", wireConfig + "./wire"},
	} {
		runs, out, err := runScopedLint(t, repo, "part", part, whole, appwire)
		if err != nil || !slices.Equal(runs, want) {
			t.Errorf("%s: runs = %q, err = %v; want %q\n%s", part, runs, err, want, out)
		}
		runs, out, err = runScopedLint(t, repo, "part", part, whole, "")
		if err != nil || !slices.Equal(runs, want[:1]) {
			t.Errorf("%s without AppWire packages: runs = %q, err = %v; want %q\n%s", part, runs, err, want[:1], out)
		}
	}

	for name, args := range map[string][]string{
		"a part's packages outside the sweep":     {"part", "rest", "./wire/... ./sub/...", ""},
		"AppWire packages outside the sweep":      {"part", "rest", "./...", "./sub/deep"},
		"a part that does not exist":              {"part", "other", whole, appwire},
		"a package pattern that matches no files": {"part", "agent", "./missing/...", ""},
	} {
		if runs, out, err := runScopedLint(t, repo, args...); err == nil {
			t.Errorf("%s: runs = %q, want a failure\n%s", name, runs, out)
		}
	}
	if err := os.RemoveAll(filepath.Join(repo, "cmd", "evener-hub")); err != nil {
		t.Fatal(err)
	}
	if runs, out, err := runScopedLint(t, repo, "part", "rest", whole, appwire); err == nil {
		t.Errorf("the hub part has no packages: runs = %q, want a failure\n%s", runs, out)
	}
}

func TestChangedLintSelectsChangedPackages(t *testing.T) {
	t.Parallel()
	repo := newScopedLintRepo(t)
	args := []string{"changed", "./... ./sub/...", "./wire"}
	check := func(want ...string) {
		t.Helper()
		runs, out, err := runScopedLint(t, repo, args...)
		if err != nil || !slices.Equal(runs, want) {
			t.Fatalf("runs = %q, err = %v; want %q\n%s", runs, err, want, out)
		}
	}
	write := func(name, body string) {
		t.Helper()
		writeTestFile(t, filepath.Join(repo, name), []byte(body), 0o644)
	}

	write("README.md", "no Go here\n")
	check()

	gittest.Run(t, repo, "rm", "-qr", "gone")
	write("wire/testdata/x/x.go", "package x\n\nvar X int\n")
	check()

	write("sub/deep/deep.go", "package deep\n\nvar Committed int\n")
	gittest.Run(t, repo, "commit", "-qam", "change")
	write("root.go", "package root\n\nvar Uncommitted int\n")
	write("fresh/fresh.go", "package fresh\n")
	check("./. ./fresh ./sub/deep")

	write("wire/wire.go", "package wire\n\nvar Changed int\n")
	check("./. ./fresh ./wire ./sub/deep", "--config .golangci-appwire.yml ./wire")

	write(".tool-versions", "golangci-lint 0.0.0\n")
	check("./... ./sub/...", "--config .golangci-appwire.yml ./wire")

	gittest.Run(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	if runs, out, err := runScopedLint(t, repo, args...); err == nil {
		t.Fatalf("runs = %q; an unknown merge base must fail the lint\n%s", runs, out)
	}
}

// TestGoimportsCheckCoversItsFiles puts a stand-in for goimports behind the go
// command, because building the real one can need the network. Like goimports
// it exits 0 when it lists a file, so what is under test is which files real
// git selects and that a finding or any failed command fails the check.
func TestGoimportsCheckCoversItsFiles(t *testing.T) {
	t.Parallel()
	repo := newScopedLintRepo(t)
	self, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	copyRepositoryFile(t, self, repo, "scripts/gate/goimports-check.sh", 0o755)
	tools := t.TempDir()
	writeTestFile(t, filepath.Join(tools, "go"), []byte(`#!/bin/sh
[ "$1 $2 $3" = "run golang.org/x/tools/cmd/goimports -l" ] || exit 9
shift 3
grep -q BROKEN "$@" && exit 1
grep -l MIXED "$@" || :
`), 0o755)
	run := func(mode string) (string, error) {
		cmd := lintScript(repo, "scripts/gate/goimports-check.sh", mode)
		cmd.Env = append(cmd.Env, "PATH="+tools+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// check wants each mode to fail exactly when it names a file.
	check := func(want map[string][]string) {
		t.Helper()
		for _, mode := range []string{"all", "changed"} {
			out, err := run(mode)
			if got := strings.Fields(out); (err != nil) != (len(want[mode]) > 0) || !slices.Equal(got, want[mode]) {
				t.Errorf("%s: named %q, err = %v; want %q", mode, got, err, want[mode])
			}
		}
	}
	write := func(name, body string) {
		t.Helper()
		writeTestFile(t, filepath.Join(repo, name), []byte(body), 0o644)
	}
	const mixed = " // MIXED\n"

	check(nil)

	gittest.Run(t, repo, "rm", "-q", "gone/gone.go")
	if err := os.Remove(filepath.Join(repo, "plain", "plain.go")); err != nil {
		t.Fatal(err)
	}
	check(nil)

	write("wire/wire.go", "//go:build eval\n\npackage wire"+mixed)
	gittest.Run(t, repo, "add", "wire")
	gittest.Run(t, repo, "commit", "-qm", "on main")
	gittest.Run(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	write("fresh file.go", "package root"+mixed)
	if out, err := run("changed"); err == nil || strings.TrimSpace(out) != "fresh file.go" {
		t.Errorf("changed: named %q, err = %v; want the untracked file", out, err)
	}
	if err := os.Remove(filepath.Join(repo, "fresh file.go")); err != nil {
		t.Fatal(err)
	}
	write("sub/deep/deep.go", "package deep"+mixed)
	check(map[string][]string{"all": {"sub/deep/deep.go", "wire/wire.go"}, "changed": {"sub/deep/deep.go"}})

	write("sub/deep/deep.go", "package deep // BROKEN\n")
	for _, mode := range []string{"all", "changed"} {
		if out, err := run(mode); err == nil {
			t.Errorf("%s: a failed goimports must fail the check\n%s", mode, out)
		}
	}

	gittest.Run(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	if out, err := run("changed"); err == nil {
		t.Errorf("an unknown merge base must fail the check\n%s", out)
	}
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	if out, err := run("all"); err == nil {
		t.Errorf("a failed file listing must fail the check\n%s", out)
	}
}

// TestGolangciLintRunsShareOneLockDirectory pins what makes golangci-lint's
// own lock, a file in its TMPDIR, cover sessions with different TMPDIRs, and
// that a run says past a captured stderr whether it is waiting for it.
func TestGolangciLintRunsShareOneLockDirectory(t *testing.T) {
	t.Parallel()
	repo := newScopedLintRepo(t)
	run := func(tmp string) (lockDir, notice string) {
		t.Helper()
		cmd := lintScript(repo, "bash", "-c", "scripts/lib/golangci-lint-serial.sh ./... 9>&2 2>/dev/null")
		cmd.Env = append(cmd.Env, "TMPDIR="+tmp)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		_, env, _ := strings.Cut(string(out), "ENV ")
		dirs := strings.Fields(env)
		if err != nil || len(dirs) != 2 || dirs[1] != tmp {
			t.Fatalf("err = %v, want the go command's scratch left in %s: %q\n%s", err, tmp, out, stderr.String())
		}
		return dirs[0], stderr.String()
	}

	first, starting := run(t.TempDir())
	writeTestFile(t, filepath.Join(first, "golangci-lint.lock"), nil, 0o600)
	second, waiting := run(t.TempDir())
	if first != second {
		t.Errorf("two TMPDIRs lock in %s and %s; they must share one directory", first, second)
	}
	if starting == "" || waiting == "" || starting == waiting {
		t.Errorf("a waiting run cannot be told from a starting one: %q and %q", waiting, starting)
	}
}

func TestGolangciLintSerialLockTimeout(t *testing.T) {
	t.Parallel()
	repo := newScopedLintRepo(t)
	ready := filepath.Join(repo, "holder.ready")
	writeTestFile(t, filepath.Join(repo, "bin", "golangci-lint"), []byte(`#!/bin/sh
echo ready >"$HOLDER_READY"
sleep 30
`), 0o755)

	ctx, cancel := context.WithCancel(context.Background())
	holder := lintScript(repo, "scripts/lib/golangci-lint-serial.sh", "./...")
	holder = exec.CommandContext(ctx, holder.Path, holder.Args[1:]...)
	holder.Dir = repo
	holder.Env = append(lintScript(repo, "scripts/lib/golangci-lint-serial.sh").Env, "HOLDER_READY="+ready)
	if err := holder.Start(); err != nil {
		t.Fatalf("start holder: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = holder.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("holder did not acquire lock and signal ready in time")
		}
		time.Sleep(25 * time.Millisecond)
	}

	waiter := lintScript(repo, "scripts/lib/golangci-lint-serial.sh", "./...")
	waiter.Env = append(waiter.Env, "EVENER_GOLANGCI_LINT_LOCK_TIMEOUT_SEC=1")
	out, err := waiter.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit when lock wait times out, got output:\n%s", out)
	}
	if holder.ProcessState != nil && holder.ProcessState.Exited() {
		t.Fatal("active holder exited before waiter timeout check completed")
	}
}

// TestGitleaksChangedScanCoversEverythingUnpushed gives gitleaks a stand-in
// that prints the log gitleaks would parse, so what is under test is which
// lines real git hands over.
func TestGitleaksChangedScanCoversEverythingUnpushed(t *testing.T) {
	t.Parallel()
	repo := newScopedLintRepo(t)
	self, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	copyRepositoryFile(t, self, repo, "scripts/ops/gitleaks-scan.sh", 0o755)
	writeTestFile(t, filepath.Join(repo, "bin", "gitleaks"), []byte(`#!/bin/sh
for arg; do case $arg in --log-opts=*) git log -p -U0 ${arg#--log-opts=} ;; esac; done
exit 3
`), 0o755)
	write := func(name, body string) {
		t.Helper()
		writeTestFile(t, filepath.Join(repo, name), []byte(body), 0o644)
	}

	write("notes.txt", "committed then removed\n")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "add")
	write("notes.txt", "clean\n")
	gittest.Run(t, repo, "commit", "-qam", "remove")
	write("root.go", "package root // uncommitted\n")
	write("new.txt", "untracked\n")
	write("cache/ignored.txt", "ignored\n")
	before := gittest.Run(t, repo, "status", "--porcelain") + gittest.Run(t, repo, "rev-parse", "HEAD")

	out, err := lintScript(repo, "scripts/ops/gitleaks-scan.sh", "changed").CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 3 {
		t.Errorf("err = %v, want gitleaks' own exit status", err)
	}
	for line, want := range map[string]bool{
		"+committed then removed":      true,
		"+package root // uncommitted": true,
		"+untracked":                   true,
		"+++ b/new.txt":                true,
		"+ignored":                     false,
		"+package plain":               false,
	} {
		if got := strings.Contains(string(out), "\n"+line+"\n"); got != want {
			t.Errorf("scanned %q = %v, want %v\n%s", line, got, want, out)
		}
	}
	if after := gittest.Run(t, repo, "status", "--porcelain") + gittest.Run(t, repo, "rev-parse", "HEAD"); after != before {
		t.Errorf("the scan changed the checkout:\n%s\nwas\n%s", after, before)
	}

	gittest.Run(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	if out, err := lintScript(repo, "scripts/ops/gitleaks-scan.sh", "changed").CombinedOutput(); err == nil {
		t.Errorf("an unknown merge base must fail the scan\n%s", out)
	}
}
