package execenv

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/internal/testwait"
)

// writeExecFixture writes an executable that a parallel test then runs through
// this package's exec path.
//
// A freshly written executable can fail execve with ETXTBSY ("text file busy"):
// os.WriteFile holds the file open for writing, and if any sibling parallel test
// forks for its own os/exec during that window, the forked child inherits the
// still-open write fd. Until that child execs, the kernel refuses to run this
// file. syscall.ForkLock is the standard guard: fork/exec takes it for writing
// (forkExec -> acquireForkLock), so holding it for reading across the whole
// write excludes any concurrent fork; once the fd is closed no child can inherit
// it. See Go issue #22315.
func writeExecFixture(t *testing.T, path, script string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestLocalExecutionEnvironment_ExecCommand_TimesOutAndKillsProcessGroup(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	res, err := env.ExecCommand(ctx, "sleep 30", 50, "", nil)
	dur := time.Since(start)

	if err == nil {
		t.Fatalf("expected error, got nil (res=%+v)", res)
	}
	if !res.TimedOut {
		t.Fatalf("expected timed_out=true, got %+v", res)
	}
	if res.ExitCode != 124 {
		t.Fatalf("exit_code: got %d want 124", res.ExitCode)
	}
	if dur > 3*time.Second {
		t.Fatalf("expected timeout handling to return quickly; took %s", dur)
	}
}

func TestLocalExecutionEnvironment_ExecCommand_ContextCancel_KillsProcessGroup(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	var res ExecResult
	var err error
	go func() {
		res, err = env.ExecCommand(ctx, "sleep 30", 30_000, "", nil)
		close(done)
	}()

	// Cancel only once the child is running, so the cancel lands on a live
	// process group rather than racing cmd.Start().
	waitForStartedChild(t, env, done, func() string { return fmt.Sprintf("%v (res=%+v)", err, res) })
	start := time.Now()
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("ExecCommand did not return promptly after context cancel")
	}
	if err == nil {
		t.Fatalf("expected error, got nil (res=%+v)", res)
	}
	if res.TimedOut {
		t.Fatalf("expected timed_out=false on cancel, got %+v", res)
	}
	if res.ExitCode != 130 {
		t.Fatalf("exit_code: got %d want 130 on cancel", res.ExitCode)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("expected cancel handling to return quickly; took %s", time.Since(start))
	}
}

func TestLocalExecutionEnvironment_ReadWriteEditFile(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("a.txt", "hello\nworld\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := env.ReadFile("a.txt", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(got, "1\thello") {
		t.Fatalf("expected tab-separated line numbers (cat -n style), got:\n%s", got)
	}
	if _, err := env.EditFile("a.txt", "world", "WORLD", false); err != nil {
		t.Fatalf("EditFile: %v", err)
	}
	b, _ := os.ReadFile(dir + "/a.txt")
	if !strings.Contains(string(b), "WORLD") {
		t.Fatalf("edit did not apply: %q", string(b))
	}
}

// TestEditFile_NoMatch_ShowsNearestText pins the near-miss diagnostic: when an
// old_string fails to match (here a partial first line that drops a leading
// "entry exists. "), the error must echo the nearest actual line verbatim so the
// model sees the dropped content and can self-correct — rather than re-submitting
// the same wrong string against a bare "not found", as a live kimi run did three
// times in a row.
func TestEditFile_NoMatch_ShowsNearestText(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	content := "  <p>\n    entry exists. The UI never displays stored values.\n  </p>\n  <section id=\"x\">\n"
	if _, err := env.WriteFile("c.html", content); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// old_string starts partway into the line, dropping the leading "entry exists. ".
	old := "    The UI never displays stored values.\n  </p>\n"
	if _, err := env.EditFile("c.html", old, "REPLACED", false); err == nil {
		t.Fatalf("expected a no-match error, got nil")
	} else if !strings.Contains(err.Error(), "entry exists. The UI never displays stored values.") {
		t.Fatalf("error must surface the nearest actual line so the dropped content is visible, got: %v", err)
	}
}

func TestLocalExecutionEnvironment_WriteFile_OutsideRoot_Rejected(t *testing.T) {
	// A confined policy rejects writes outside the workspace.
	root := t.TempDir()
	outside := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted}
	t.Cleanup(env.Cleanup)

	target := filepath.Join(outside, "evil.go")
	if _, err := env.WriteFile(target, "pwned"); err == nil {
		t.Fatalf("WriteFile outside RootDir should fail; it returned nil err")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("file should not exist after rejected write; stat err=%v", err)
	}
}

func TestLocalExecutionEnvironment_EditFile_OutsideRoot_Rejected(t *testing.T) {
	// Editing a pre-existing file outside the worktree must fail without
	// touching the file's contents.
	root := t.TempDir()
	outside := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted}
	t.Cleanup(env.Cleanup)

	target := filepath.Join(outside, "existing.go")
	original := "package foo\n// do not touch\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	if _, err := env.EditFile(target, "do not touch", "TOUCHED", false); err == nil {
		t.Fatalf("EditFile outside RootDir should fail; it returned nil err")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("re-read seed file: %v", err)
	}
	if string(got) != original {
		t.Fatalf("seed file contents mutated despite rejected edit:\nwant: %q\ngot:  %q", original, string(got))
	}
}

func TestLocalExecutionEnvironment_ExecCommand_WorkingDirOutsideRoot_Rejected(t *testing.T) {
	// A confined policy rejects command working directories outside the workspace.
	root := t.TempDir()
	outside := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted}
	t.Cleanup(env.Cleanup)

	res, err := env.ExecCommand(context.Background(), "pwd", 1000, outside, nil)
	if err == nil {
		t.Fatalf("ExecCommand with workingDir outside RootDir should fail; got res=%+v", res)
	}
	if res.ExitCode == 0 {
		t.Fatalf("ExecCommand with workingDir outside RootDir should report non-zero exit; got %+v", res)
	}
}

func TestLocalExecutionEnvironment_WriteFile_DotDotEscape_Rejected(t *testing.T) {
	// Relative paths that resolve outside RootDir via `..` segments must be
	// rejected after cleaning, even though no explicit absolute path was
	// given.
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)
	env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted}
	t.Cleanup(env.Cleanup)

	// `../escape.txt` cleans to the parent of RootDir.
	if _, err := env.WriteFile("../escape.txt", "nope"); err == nil {
		t.Fatalf("WriteFile with ../ that escapes RootDir should fail; it returned nil err")
	}
	// Verify the file was not created on disk (a write-then-reject bug would
	// pass the error check above but still leave the file present).
	escapePath := filepath.Join(filepath.Dir(root), "escape.txt")
	if _, statErr := os.Stat(escapePath); !os.IsNotExist(statErr) {
		t.Fatalf("escape file must not exist after rejected write; stat=%v", statErr)
	}
}

func TestReadFile_BinaryAndMedia(t *testing.T) {
	png := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x01}
	tiff := []byte{'I', 'I', 0x2a, 0x00, 0x08, 0x00, 0x00, 0x00}
	pdf := []byte("%PDF-1.4 fake content\x00\x01\x02")
	for _, tc := range []struct {
		name       string
		file       string
		data       []byte
		wantPrefix string
		wantRound  bool
		wantErr    bool
	}{
		{"png", "test.png", png, "[image:", true, false},
		{"tiff magic", "frame.data", tiff, "[image: tiff,", false, false},
		{"non-image binary", "data.bin", []byte{0x00, 0x01, 0x02, 0x03}, "", false, true},
		{"pdf", "invoice.pdf", pdf, "[document:", true, false},
		{"pdf magic", "mystery.dat", []byte("%PDF-1.7 some content\x00"), "[document:", false, false},
		{"pdf extension", "scan.pdf", []byte("\r\n%PDF-1.7 content"), "[document:", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.file), tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := NewLocalExecutionEnvironment(dir).ReadFile(tc.file, nil, nil)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "binary") {
					t.Fatalf("got err=%v, want binary error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", tc.file, err)
			}
			if !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("prefix = %q, want %q", got[:min(len(got), 50)], tc.wantPrefix)
			}
			if tc.wantRound {
				_, rest, ok := strings.Cut(got, "\n")
				if !ok {
					t.Fatal("missing newline before base64 payload")
				}
				decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(rest))
				if decErr != nil || !bytes.Equal(decoded, tc.data) {
					t.Fatalf("base64 round-trip mismatch: err=%v len=%d want=%d", decErr, len(decoded), len(tc.data))
				}
			}
		})
	}
}

// TestReadFile_MissingFile_SuggestsSiblingInParentDir pins case (a) of the
// ENOENT "did you mean" algorithm: when the requested path's parent directory
// exists but the file itself does not, the error names an existing sibling
// whose basename is a close fuzzy match.
func TestReadFile_MissingFile_SuggestsSiblingInParentDir(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if err := os.WriteFile(filepath.Join(dir, "session_tools.go"), []byte("package agent\n"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := env.ReadFile("session_tolls.go", nil, nil)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !strings.Contains(err.Error(), "session_tools.go") {
		t.Fatalf("expected suggestion naming session_tools.go, got: %v", err)
	}
	if !strings.Contains(err.Error(), "Did you mean") {
		t.Fatalf("expected 'Did you mean' suggestion text, got: %v", err)
	}
}

// TestReadFile_MissingFile_NoSuggestionWhenNothingClose confirms the
// suggestion is omitted (not fabricated) when nothing in the parent
// directory is a plausible fuzzy match.
func TestReadFile_MissingFile_NoSuggestionWhenNothingClose(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if err := os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := env.ReadFile("zzzzzzzzzzzzzzzzzzzz.go", nil, nil)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if strings.Contains(err.Error(), "Did you mean") {
		t.Fatalf("unexpected suggestion when nothing is close: %v", err)
	}
}

// TestReadFile_DoubledPathSegment_WalksUpToNearestExistingAncestor pins case
// (b): a path that duplicates a directory segment (e.g. an agent mistakenly
// repeating ".../worktrees/x/worktrees/x/file.go") doesn't exist anywhere
// along its full length, but walking up to the nearest existing ancestor and
// fuzzy-matching the requested basename against ITS listing finds the real
// file, collapsed back to its actual location.
func TestReadFile_DoubledPathSegment_WalksUpToNearestExistingAncestor(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	realDir := filepath.Join(dir, "worktrees", "x")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "file.go"), []byte("package x\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Doubled "worktrees/x" segment: worktrees/x/worktrees/x/file.go doesn't
	// exist, nor does worktrees/x/worktrees; worktrees/x is the nearest
	// existing ancestor and its listing contains an exact match on file.go.
	doubled := filepath.Join("worktrees", "x", "worktrees", "x", "file.go")
	_, err := env.ReadFile(doubled, nil, nil)
	if err == nil {
		t.Fatal("expected error for missing doubled-segment path")
	}
	wantSuggestion := filepath.Join(realDir, "file.go")
	if !strings.Contains(err.Error(), wantSuggestion) {
		t.Fatalf("expected suggestion naming %q, got: %v", wantSuggestion, err)
	}
}

func TestEditFile_FuzzyMatchWhitespace(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	// Write a file with specific indentation.
	original := "func foo() {\n\tbar := 1\n\tbaz  :=  2\n}\n"
	if _, err := env.WriteFile("a.go", original); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Try to edit with slightly different whitespace (spaces vs tabs, extra spaces).
	// Exact match fails, but fuzzy (whitespace-normalized) match should succeed.
	result, err := env.EditFile("a.go", "baz := 2", "baz := 42", false)
	if err != nil {
		t.Fatalf("EditFile with whitespace difference should succeed via fuzzy match: %v", err)
	}
	if !strings.Contains(result, "whitespace normalization") {
		t.Errorf("expected note about whitespace normalization in result: %q", result)
	}
	// Verify the replacement was applied.
	b, _ := os.ReadFile(filepath.Join(dir, "a.go"))
	if !strings.Contains(string(b), "baz := 42") {
		t.Fatalf("edit did not apply fuzzy match: %q", string(b))
	}
}

// Whitespace the file doesn't hold is no match for a line of other whitespace.
func TestEditFileFindsNoFuzzyMatchForBlankText(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	const original = "a\n    \nb\n"
	if _, err := env.WriteFile("a.txt", original); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EditFile("a.txt", "\t", "c", false); err == nil {
		t.Error("an edit of blank text the file doesn't hold succeeded")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != original {
		t.Errorf("the file holds %q, %v, want it unchanged", got, err)
	}
}

func TestEditFile_FuzzyMatch_CompletelyWrongString_StillFails(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("a.go", "func foo() {}\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := env.EditFile("a.go", "completely_nonexistent_string", "replacement", false)
	if err == nil {
		t.Fatal("expected error for completely wrong old_string, got nil")
	}
}

func TestLocalExecutionEnvironment_ListDirectory_Depth(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("a.txt", "a"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := env.WriteFile("sub/b.txt", "b"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ents1, err := env.ListDirectory("", 1)
	if err != nil {
		t.Fatalf("ListDirectory depth=1: %v", err)
	}
	seen := map[string]bool{}
	for _, e := range ents1 {
		seen[e.Name] = true
	}
	if !seen["a.txt"] || !seen["sub"] {
		t.Fatalf("depth=1 entries: %+v", ents1)
	}
	if seen["sub/b.txt"] {
		t.Fatalf("did not expect nested entries at depth=1: %+v", ents1)
	}

	ents2, err := env.ListDirectory("", 2)
	if err != nil {
		t.Fatalf("ListDirectory depth=2: %v", err)
	}
	seen = map[string]bool{}
	for _, e := range ents2 {
		seen[e.Name] = true
	}
	if !seen["sub/b.txt"] {
		t.Fatalf("expected nested entry at depth=2: %+v", ents2)
	}
}

func TestLocalExecutionEnvironment_ListDirectory_Flags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink/exec-bit semantics differ on Windows")
	}
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("plain.txt", "hi"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write exec: %v", err)
	}
	if err := os.Symlink("plain.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := env.WriteFile("l1/l2/l3/leaf.txt", "leaf"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ents, err := env.ListDirectory("", 4)
	if err != nil {
		t.Fatalf("ListDirectory: %v", err)
	}
	byName := map[string]DirEntry{}
	for _, e := range ents {
		byName[e.Name] = e
	}
	for _, tc := range []struct {
		name      string
		entry     string
		checkExec bool
		wantExec  bool
		wantLink  bool
		wantSize  int64
	}{
		{name: "plain file", entry: "plain.txt", checkExec: true},
		{name: "executable file", entry: "run.sh", checkExec: true, wantExec: true},
		{name: "symlink", entry: "link", wantLink: true},
		{name: "deep leaf", entry: filepath.Join("l1", "l2", "l3", "leaf.txt"), wantSize: int64(len("leaf"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := byName[tc.entry]
			if !ok {
				t.Fatalf("missing entry; entries: %+v", ents)
			}
			if (tc.checkExec && e.IsExec != tc.wantExec) || e.IsSymlink != tc.wantLink {
				t.Fatalf("%s = %+v, want exec=%v symlink=%v", tc.entry, e, tc.wantExec, tc.wantLink)
			}
			if tc.wantSize != 0 && e.Size != tc.wantSize {
				t.Fatalf("%s size = %d, want %d", tc.entry, e.Size, tc.wantSize)
			}
		})
	}
}

// Both directory walks report each file's modification time.
func TestListDirectoryReportsModTime(t *testing.T) {
	t.Parallel()
	stamp := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	seed := func(t *testing.T, dir string) {
		t.Helper()
		path := filepath.Join(dir, "sub", "page.md")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, entries []DirEntry) {
		t.Helper()
		for _, entry := range entries {
			if entry.Name == filepath.Join("sub", "page.md") {
				if !entry.ModTime.Equal(stamp) {
					t.Fatalf("ModTime=%v want %v", entry.ModTime, stamp)
				}
				return
			}
		}
		t.Fatalf("page missing from %+v", entries)
	}
	t.Run("confined", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		env, err := NewConfinedFileEnvironment(root, "scope")
		if err != nil {
			t.Fatal(err)
		}
		defer env.Cleanup()
		seed(t, filepath.Join(root, "scope"))
		entries, err := env.ListDirectory(env.WorkingDirectory(), 4)
		if err != nil {
			t.Fatal(err)
		}
		check(t, entries)
	})
	t.Run("unsandboxed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seed(t, dir)
		entries, err := NewLocalExecutionEnvironment(dir).ListDirectory(dir, 4)
		if err != nil {
			t.Fatal(err)
		}
		check(t, entries)
	})
}

func TestExecCommand_AddsVenvBinToPATH_WhenPresent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell/path semantics differ on windows")
	}

	dir := t.TempDir()
	venvBin := filepath.Join(dir, "venv", "bin")
	mkdirAll(t, venvBin)

	cmdName := "_evener_venv_marker_cmd"
	scriptPath := filepath.Join(venvBin, cmdName)
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho venv_ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	// 30s timeout: a parallel `go test ./...` run can starve fork+exec long
	// enough that a 5s timeout flakes here even though the test does
	// trivial work. The assertion is about PATH wiring, not latency.
	res, err := env.ExecCommand(context.Background(), cmdName, 30_000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (stdout=%q stderr=%q)", err, res.Stdout, res.Stderr)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit_code=%d want 0 (stdout=%q stderr=%q)", res.ExitCode, res.Stdout, res.Stderr)
	}
	if strings.TrimSpace(res.Stdout) != "venv_ok" {
		t.Fatalf("stdout=%q want %q", res.Stdout, "venv_ok\n")
	}
}

func TestExecCommand_DoesNotInventVenvBinPATH_WhenAbsent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell/path semantics differ on windows")
	}

	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)

	cmdName := "_evener_nonexistent_venv_cmd"
	res, err := env.ExecCommand(context.Background(), cmdName, 30_000, "", nil)
	if err == nil {
		t.Fatalf("expected error (stdout=%q stderr=%q)", res.Stdout, res.Stderr)
	}
	// /bin/bash uses 127 for command-not-found.
	if res.ExitCode != 127 {
		t.Fatalf("exit_code=%d want 127 (stdout=%q stderr=%q)", res.ExitCode, res.Stdout, res.Stderr)
	}
}

func TestGrepNative_ExplicitSymlinkRoots(t *testing.T) {
	root := t.TempDir()
	targetDir := filepath.Join(root, "target-dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(targetDir, "target.txt")
	writeTestFile(t, targetFile, "needle in target\n")
	fileLink := filepath.Join(root, "file-link")
	dirLink := filepath.Join(root, "dir-link")
	if err := os.Symlink(targetFile, fileLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(targetDir, dirLink); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}

	env := NewLocalExecutionEnvironment(root)
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	for _, tc := range []struct {
		name string
		mode string
		want string
	}{
		{name: "default", mode: "", want: "1:needle in target"},
		{name: "content", mode: "content", want: "1:needle in target"},
		{name: "files", mode: "files_with_matches", want: "file-link"},
		{name: "count", mode: "count", want: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := env.Grep(context.Background(), "needle", fileLink, "", false, 100, tc.mode)
			if err != nil {
				t.Fatalf("file symlink mode %q: %v", tc.mode, err)
			}
			if got != tc.want {
				t.Fatalf("file symlink mode %q = %q, want %q", tc.mode, got, tc.want)
			}

			got, err = env.Grep(context.Background(), "needle", dirLink, "", false, 100, tc.mode)
			if err != nil {
				t.Fatalf("directory symlink mode %q: %v", tc.mode, err)
			}
			if got != "" {
				t.Fatalf("directory symlink mode %q followed target: got %q", tc.mode, got)
			}
		})
	}
}

func TestGrepRejectsInvalidPattern(t *testing.T) {
	for _, tc := range []struct {
		name        string
		content     string
		pattern     string
		useFallback bool
	}{
		{name: "native reader", content: "hello\n", pattern: "[invalid"},
		{name: "ripgrep absent fallback", content: "x\n", pattern: "[invalid", useFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.useFallback {
				orig := execLookPath
				t.Cleanup(func() { execLookPath = orig })
				execLookPath = func(string) (string, error) { return "", errors.New("ripgrep absent") }
			}
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "a.txt"), tc.content)
			env := NewLocalExecutionEnvironment(dir)
			var err error
			if tc.useFallback {
				_, err = env.Grep(context.Background(), tc.pattern, "", "", false, 100, "")
			} else {
				_, err = env.grepNative(context.Background(), tc.pattern, dir, "", false, 100, "")
			}
			if err == nil {
				t.Fatal("expected error for invalid regex")
			}
			if !strings.Contains(err.Error(), "invalid regex") {
				t.Fatalf("expected 'invalid regex' error, got: %v", err)
			}
		})
	}
}

// TestBuildRipgrepArgs_DashPatternGetsLiteralSeparator: a pattern that itself
// looks like a flag (e.g. "--font-size-body") must not be parsed by rg as an
// option. buildRipgrepArgsWithFilters must emit a literal "--" immediately
// before the pattern so everything after it is positional.
func TestBuildRipgrepArgs_DashPatternGetsLiteralSeparator(t *testing.T) {
	args := buildRipgrepArgsWithFilters("content", false, nil, "--font-size-body", "/root", 0)
	dashIdx := -1
	for i, a := range args {
		if a == "--" {
			dashIdx = i
			break
		}
	}
	if dashIdx == -1 {
		t.Fatalf("expected a literal \"--\" separator in args, got: %v", args)
	}
	if args[dashIdx+1] != "--font-size-body" {
		t.Fatalf("expected pattern immediately after \"--\", got: %v", args)
	}
	if args[dashIdx+2] != "/root" {
		t.Fatalf("expected dir immediately after pattern, got: %v", args)
	}
}

func TestExecArgv_PreservesArgvAndExitSemantics(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("script argv fixture uses POSIX sh")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "argv-fixture")
	writeExecFixture(t, script, "#!/bin/sh\nprintf '<%s>\\n' \"$1\"\nprintf 'err:<%s>\\n' \"$2\" >&2\nexit 7\n")
	env := NewLocalExecutionEnvironment(dir)

	// timeoutMS is generous on purpose: this test asserts argv preservation and
	// exit-code semantics, not exec latency. A tight budget here flakes under
	// concurrent test-suite load, where scheduling delays (not a hang) can push
	// a trivial subprocess past a few seconds of wall clock. t.Context() is the
	// real deadline, so a genuine hang still fails the run.
	res, err := env.ExecArgv(t.Context(), script, []string{"one two; echo nope", "stderr value"}, 300_000, "", nil)
	if err == nil {
		t.Fatal("ExecArgv returned nil error for exit 7")
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7 (res=%+v, err=%v)", res.ExitCode, res, err)
	}
	if res.Stdout != "<one two; echo nope>\n" {
		t.Fatalf("stdout = %q, want exact argv preservation", res.Stdout)
	}
	if res.Stderr != "err:<stderr value>\n" {
		t.Fatalf("stderr = %q, want fixture stderr", res.Stderr)
	}
}

func TestExecArgv_UsesInjectedLocalVenvPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("script argv fixture uses POSIX sh")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, ".venv", "bin")
	mkdirAll(t, bin)
	script := filepath.Join(bin, "evener-execargv-venv-fixture")
	writeExecFixture(t, script, "#!/bin/sh\nprintf 'venv:<%s>\\n' \"$1\"\n")
	env := NewLocalExecutionEnvironment(dir)

	// See the comment in TestExecArgv_PreservesArgvAndExitSemantics: this test
	// asserts venv PATH injection, not exec latency, so the timeout budget is
	// generous and t.Context() (not the budget) is the real deadline.
	res, err := env.ExecArgv(t.Context(), "evener-execargv-venv-fixture", []string{"value"}, 300_000, "", nil)
	if err != nil {
		t.Fatalf("ExecArgv: %v (res=%+v)", err, res)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0 (res=%+v)", res.ExitCode, res)
	}
	if res.Stdout != "venv:<value>\n" {
		t.Fatalf("stdout = %q, want local venv executable output", res.Stdout)
	}
}

func TestShellCommand_ReturnsValidCmd(t *testing.T) {
	cmd := shellCommand("echo test")
	if cmd == nil {
		t.Fatal("shellCommand returned nil")
	}
	if runtime.GOOS == "windows" {
		if cmd.Path == "" || !strings.Contains(cmd.Path, "cmd") {
			t.Errorf("on windows, expected cmd.exe, got: %s", cmd.Path)
		}
	} else {
		if filepath.Base(cmd.Path) != "bash" {
			t.Errorf("on unix, expected bash, got: %s", cmd.Path)
		}
		wantArgs := []string{"-o", "pipefail", "-c", "echo test"}
		if !reflect.DeepEqual(cmd.Args[1:], wantArgs) {
			t.Errorf("on unix, args = %v, want %v", cmd.Args[1:], wantArgs)
		}
	}
}

func TestShellCommandUsesBashWhenBinBashIsMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell contract does not apply on windows")
	}

	originalGOOS, originalShellStat, originalLookPath := runtimeGOOS, shellStat, execLookPath
	t.Cleanup(func() {
		runtimeGOOS, shellStat, execLookPath = originalGOOS, originalShellStat, originalLookPath
	})
	runtimeGOOS = "linux"
	shellStat = func(string) (os.FileInfo, error) { return nil, fs.ErrNotExist }
	execLookPath = func(name string) (string, error) {
		if name != "bash" {
			t.Fatalf("shell resolver looked up %q, want bash", name)
		}
		return "/fixture/bin/bash", nil
	}

	cmd := shellCommand("false | tail -1")
	if filepath.Clean(cmd.Path) != "/fixture/bin/bash" {
		t.Fatalf("shell path = %q, want PATH-resolved Bash", cmd.Path)
	}
	if filepath.Base(cmd.Path) == "sh" {
		t.Fatalf("shell path = %q, must not fall back to an incompatible sh", cmd.Path)
	}
	if !reflect.DeepEqual(cmd.Args[1:3], []string{"-o", "pipefail"}) {
		t.Fatalf("shell args = %v, want pipefail option", cmd.Args)
	}
}

func TestShellCommandDoesNotFallbackToShWhenBashIsUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell contract does not apply on windows")
	}

	originalGOOS, originalShellStat, originalLookPath := runtimeGOOS, shellStat, execLookPath
	t.Cleanup(func() {
		runtimeGOOS, shellStat, execLookPath = originalGOOS, originalShellStat, originalLookPath
	})
	runtimeGOOS = "linux"
	shellStat = func(string) (os.FileInfo, error) { return nil, fs.ErrNotExist }
	execLookPath = func(string) (string, error) { return "", fs.ErrNotExist }

	cmd := shellCommand("false | tail -1")
	if filepath.Base(cmd.Path) != "bash" {
		t.Fatalf("shell path = %q, want an explicit Bash start failure rather than /bin/sh", cmd.Path)
	}
	if !reflect.DeepEqual(cmd.Args[1:3], []string{"-o", "pipefail"}) {
		t.Fatalf("shell args = %v, want pipefail option", cmd.Args)
	}
}

func TestCleanup_TerminatesRunningProcesses(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx := context.Background()

	// Start a long-running command in a goroutine.
	done := make(chan struct{})
	var err error
	go func() {
		_, err = env.ExecCommand(ctx, "sleep 60", 120_000, "", nil)
		close(done)
	}()

	// Cleanup only terminates what the tracker holds, so wait for the pid to be
	// registered: a Cleanup that runs before cmd.Start() is a no-op and leaves
	// the command running past the test.
	waitForStartedChild(t, env, done, func() string { return fmt.Sprintf("%v", err) })

	// Cleanup should terminate the process.
	env.Cleanup()

	// The goroutine should finish promptly (within 5s, which includes the 2s SIGTERM wait).
	select {
	case <-done:
		// success
	case <-time.After(5 * time.Second):
		t.Fatal("ExecCommand did not return after Cleanup()")
	}
}

// waitForStartedChild waits until env has registered a running child, the
// observable that cmd.Start() returned. If ExecCommand returns first, it fails
// with describe's account of that return instead of waiting out the budget.
func waitForStartedChild(t *testing.T, env *LocalExecutionEnvironment, done <-chan struct{}, describe func() string) {
	t.Helper()
	testwait.Until(t, "ExecCommand to start the child", func() bool {
		select {
		case <-done:
			t.Fatalf("ExecCommand returned before registering a child: %s", describe())
		default:
		}
		found := false
		env.runningPIDs.Range(func(_, _ any) bool {
			found = true
			return false
		})
		return found
	})
}

func TestLocalExecutionEnvironment_InitializeCleanup(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if err := env.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	// Exercise a real operation to verify Initialize left usable state, not
	// just that it returned nil (a mutation zeroing runningPIDs would cause
	// ExecCommand to panic even though Initialize returned nil).
	res, err := env.ExecCommand(context.Background(), "echo ok", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand after Initialize: %v", err)
	}
	if !strings.Contains(res.Stdout, "ok") {
		t.Fatalf("expected 'ok' in stdout, got: %q", res.Stdout)
	}
	env.Cleanup()
}

func TestLocalExecutionEnvironment_OSVersion_ReturnsActualVersion(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	version := env.OSVersion()
	// Should NOT be just "darwin/arm64" or "linux/amd64".
	if version == runtime.GOOS+"/"+runtime.GOARCH {
		t.Errorf("OSVersion should return actual version, not GOOS/GOARCH, got %q", version)
	}
	// Should contain something that looks like a version number.
	matched, _ := regexp.MatchString(`\d+\.\d+`, version)
	if !matched {
		t.Errorf("OSVersion should contain a version number, got %q", version)
	}
}

// TestResolveOSVersionFallsBackWhenProbeFails forces the uname/ver probe command
// to fail and asserts resolveOSVersion returns the GOOS/GOARCH fallback string.
// This drives the previously-uncovered probe-error path + fallback return
// through the execCommandContext seam, without depending on the host's uname.
func TestResolveOSVersionFallsBackWhenProbeFails(t *testing.T) {
	orig := execCommandContext
	t.Cleanup(func() { execCommandContext = orig })
	missing := filepath.Join(t.TempDir(), "no-such-probe-binary")
	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// A path that cannot exist, so .Output() returns a start error and the
		// switch arm falls through to the GOOS/GOARCH fallback.
		return exec.CommandContext(ctx, missing)
	}

	got := resolveOSVersion()
	want := runtime.GOOS + "/" + runtime.GOARCH
	if got != want {
		t.Fatalf("resolveOSVersion() = %q, want fallback %q", got, want)
	}
}

func TestSubagent_WorkingDir_SharesParentPIDTracking(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	childEnv := env.WithWorkingDirectory(subDir)
	if childEnv.WorkingDirectory() != subDir {
		t.Fatalf("child working dir: %q, want %q", childEnv.WorkingDirectory(), subDir)
	}

	// Store a fake PID in the child; defer its removal so Cleanup() never
	// tries to signal it, even if an assertion below calls t.Fatal first.
	childEnv.runningPIDs.Store(12345, struct{}{})
	defer env.runningPIDs.Delete(12345)

	_, ok := env.runningPIDs.Load(12345)
	if !ok {
		t.Fatal("PID stored in child env not visible in parent env — PID tracking is not shared")
	}
}

func TestFilesystem(t *testing.T) {
	t.Run("default uses host filesystem", func(t *testing.T) {
		e := &LocalExecutionEnvironment{}
		path := filepath.Join(t.TempDir(), "written-through-default-fs")
		const want = "host payload"
		if err := afero.WriteFile(e.filesystem(), path, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("host file = %q, %v; want %q", got, err, want)
		}
		if e.filesystem() != e.fs {
			t.Fatal("filesystem() did not reuse its initialized filesystem")
		}
	})
	t.Run("uses injected filesystem without leaking to host", func(t *testing.T) {
		memfs := afero.NewMemMapFs()
		e := &LocalExecutionEnvironment{fs: memfs}
		path := filepath.Join(t.TempDir(), "only-in-memfs")
		const want = "memory payload"
		if err := afero.WriteFile(e.filesystem(), path, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := afero.ReadFile(memfs, path); err != nil || string(got) != want {
			t.Fatalf("injected file = %q, %v; want %q", got, err, want)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("injected write leaked to host: %v", err)
		}
	})
}

func TestGlob_RelativeAndAbsoluteBase(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	mkdirAll(t, sub)
	target := filepath.Join(sub, "c.txt")
	writeTestFile(t, target, "c")
	env := NewLocalExecutionEnvironment(dir)
	for _, base := range []string{"sub", sub} {
		got, err := env.Glob(t.Context(), "*.txt", base)
		if err != nil || len(got) != 1 || got[0] != target {
			t.Fatalf("Glob(base=%q) = %v, %v; want [%s]", base, got, err, target)
		}
	}

	t.Run("default base orders newest first then path", func(t *testing.T) {
		orderDir := t.TempDir()
		older := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
		newer := time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			name  string
			mtime time.Time
		}{
			{"aaa.go", older},
			{"bbb.go", older},
			{"zzz.go", newer},
		} {
			p := filepath.Join(orderDir, tc.name)
			writeTestFile(t, p, "package x\n")
			if err := os.Chtimes(p, tc.mtime, tc.mtime); err != nil {
				t.Fatal(err)
			}
		}
		got, err := NewLocalExecutionEnvironment(orderDir).Glob(t.Context(), "*.go", "")
		want := []string{
			filepath.Join(orderDir, "zzz.go"),
			filepath.Join(orderDir, "aaa.go"),
			filepath.Join(orderDir, "bbb.go"),
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("Glob(default base) = %v, %v; want %v", got, err, want)
		}
	})
}

// --- filteredEnv / filteredEnvWithPolicy ---------------------------------

func envToMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func TestFilteredEnvWithPolicy(t *testing.T) {
	tests := []struct {
		name    string
		policy  EnvVarPolicy
		parent  map[string]string
		extras  map[string]string
		present []string
		absent  []string
		want    map[string]string
		wantLen int
	}{
		{
			name:    "default filters sensitive parent variables",
			policy:  EnvPolicyDefault,
			parent:  map[string]string{"MY_API_KEY": "secret", "MY_SECRET": "secret2"},
			present: []string{"PATH"},
			absent:  []string{"MY_API_KEY", "MY_SECRET"},
		},
		{
			name:   "default filters secret extras and keeps ordinary ones",
			policy: EnvPolicyDefault,
			parent: map[string]string{"FOO_SECRET": "s", "NORMAL_VAR": "ok"},
			extras: map[string]string{"EXTRA_TOKEN": "leak", "EXTRA_OK": "keep"},
			absent: []string{"FOO_SECRET", "EXTRA_TOKEN"},
			want:   map[string]string{"NORMAL_VAR": "ok", "EXTRA_OK": "keep"},
		},
		{
			name:    "default keeps language toolchain variables",
			policy:  EnvPolicyDefault,
			parent:  map[string]string{"CARGO_HOME": "/test/CARGO_HOME", "NVM_DIR": "/test/NVM_DIR", "RUSTUP_HOME": "/test/RUSTUP_HOME", "PYENV_ROOT": "/test/PYENV_ROOT"},
			present: []string{"CARGO_HOME", "NVM_DIR", "RUSTUP_HOME", "PYENV_ROOT"},
		},
		{
			name:    "default excludes token password and credential names",
			policy:  EnvPolicyDefault,
			parent:  map[string]string{"MY_TOKEN": "secret", "DB_PASSWORD": "secret", "AWS_CREDENTIAL": "secret", "SAFE_VAR": "visible"},
			absent:  []string{"MY_TOKEN", "DB_PASSWORD", "AWS_CREDENTIAL"},
			present: []string{"SAFE_VAR"},
		},
		{
			name:   "all includes sensitive parent variables and extras",
			policy: EnvPolicyAll,
			parent: map[string]string{"SOME_SECRET": "sekret"},
			extras: map[string]string{"X": "1"},
			want:   map[string]string{"SOME_SECRET": "sekret", "X": "1"},
		},
		{
			name:    "none inherits no parent variables and carries only extras",
			policy:  EnvPolicyNone,
			parent:  map[string]string{"SOME_MARKER": "present"},
			extras:  map[string]string{"X": "1"},
			absent:  []string{"SOME_MARKER"},
			want:    map[string]string{"X": "1"},
			wantLen: 1,
		},
		{
			name:    "core only keeps PATH and excludes arbitrary parent variables",
			policy:  EnvPolicyCoreOnly,
			parent:  map[string]string{"SOME_MARKER": "present", "PATH": "/usr/bin"},
			extras:  map[string]string{"X": "1"},
			present: []string{"PATH"},
			absent:  []string{"SOME_MARKER"},
			want:    map[string]string{"X": "1"},
		},
		{
			// A spawned go must see the Go settings the sandbox resolved at session start:
			// the go env file (GOENV, else under the user config directory XDG_CONFIG_HOME
			// moves) and the build cache the overlay serves (GOCACHE, else under
			// XDG_CACHE_HOME). Core-only environments keep all four.
			name:   "core only keeps Go environment settings",
			policy: EnvPolicyCoreOnly,
			parent: map[string]string{"GOENV": "/custom/go/env", "XDG_CONFIG_HOME": "/custom/config", "XDG_CACHE_HOME": "/custom/cache", "GOCACHE": "/custom/gocache"},
			want:   map[string]string{"GOENV": "/custom/go/env", "XDG_CONFIG_HOME": "/custom/config", "XDG_CACHE_HOME": "/custom/cache", "GOCACHE": "/custom/gocache"},
		},
		{
			name:    "core only keeps language toolchain variables",
			policy:  EnvPolicyCoreOnly,
			parent:  map[string]string{"CARGO_HOME": "/home/user/.cargo", "NVM_DIR": "/home/user/.nvm", "RUSTUP_HOME": "/home/user/.rustup", "PYENV_ROOT": "/home/user/.pyenv"},
			present: []string{"CARGO_HOME", "NVM_DIR", "RUSTUP_HOME", "PYENV_ROOT"},
		},
		{
			name:   "default filters sensitive and keeps ordinary parent variables",
			policy: EnvPolicyDefault,
			parent: map[string]string{"DEF_SECRET": "s", "DEF_NORMAL": "ok"},
			absent: []string{"DEF_SECRET"},
			want:   map[string]string{"DEF_NORMAL": "ok"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.parent {
				t.Setenv(k, v)
			}
			var env []string
			if tc.policy == EnvPolicyDefault {
				env = filteredEnv(tc.extras)
			} else {
				env = filteredEnvWithPolicy(tc.policy, tc.extras)
			}
			got := envToMap(env)
			for _, name := range tc.present {
				if _, ok := got[name]; !ok {
					t.Errorf("%s should be present", name)
				}
			}
			for _, name := range tc.absent {
				if _, ok := got[name]; ok {
					t.Errorf("%s should be absent", name)
				}
			}
			for name, want := range tc.want {
				if got[name] != want {
					t.Errorf("%s = %q, want %q", name, got[name], want)
				}
			}
			if tc.wantLen != 0 && len(got) != tc.wantLen {
				t.Errorf("environment carries %d variables, want %d", len(got), tc.wantLen)
			}
		})
	}
}

func TestExecCommand_CoreOnlyEnvPolicyWithExtra(t *testing.T) {
	t.Setenv("EVENER_TEST_MARKER", "should_not_appear")

	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyCoreOnly

	extra := map[string]string{"MY_CUSTOM": "hello"}
	res, err := env.ExecCommand(context.Background(), "env", 5000, "", extra)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	out := res.Stdout
	for _, want := range []string{"PATH=", "HOME=", "MY_CUSTOM=hello"} {
		if !strings.Contains(out, want) {
			t.Errorf("core-only child output should include %q", want)
		}
	}
	if strings.Contains(out, "EVENER_TEST_MARKER=") {
		t.Fatal("core-only child should not include arbitrary parent vars")
	}
}

// --- injectLocalVenvPath -------------------------------------------------

func TestInjectLocalVenvPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bin dir name differs on windows")
	}
	root := t.TempDir()
	venvBin := filepath.Join(root, ".venv", "bin")
	mkdirAll(t, venvBin)
	sep := string(os.PathListSeparator)
	emptyRoot := t.TempDir()
	for _, tc := range []struct {
		name  string
		env   []string
		roots []string
		want  string
		isNil bool
	}{
		{"prepends bin", []string{"PATH=/usr/bin"}, []string{root}, venvBin + sep + "/usr/bin", false},
		{"repeated root once", []string{"PATH=/usr/bin"}, []string{root, root}, venvBin + sep + "/usr/bin", false},
		{"sets PATH when absent", []string{"HOME=/home/x"}, []string{root}, venvBin, false},
		{"dedupes existing entry", []string{"PATH=" + venvBin + sep + "/usr/bin"}, []string{root}, venvBin + sep + "/usr/bin", false},
		{"empty env unchanged", nil, []string{"/x"}, "", true},
		{"empty roots unchanged", []string{"PATH=/usr/bin"}, nil, "/usr/bin", false},
		{"no venv unchanged", []string{"PATH=/usr/bin"}, []string{emptyRoot}, "/usr/bin", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := injectLocalVenvPath(tc.env, tc.roots)
			if tc.isNil {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			if m := envToMap(got); m["PATH"] != tc.want {
				t.Fatalf("PATH = %q, want %q", m["PATH"], tc.want)
			}
		})
	}
}

// --- fuzzy edit matching -------------------------------------------------

func TestEditFile_FuzzyMultiLineWindow(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	original := "line one\n    indented two\n\tindented three\nline four\n"
	if _, err := env.WriteFile("m.txt", original); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// old_string spans two lines but with normalized (single-space) whitespace.
	old := "indented two\nindented three"
	res, err := env.EditFile("m.txt", old, "REPLACED", false)
	if err != nil {
		t.Fatalf("EditFile multi-line fuzzy: %v", err)
	}
	if !strings.Contains(res, "whitespace normalization") {
		t.Fatalf("expected whitespace-normalization note, got %q", res)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "m.txt"))
	if !strings.Contains(string(b), "REPLACED") {
		t.Fatalf("multi-line fuzzy replacement not applied: %q", string(b))
	}
}

func TestEditFile_GenuinelyAbsent_NoNearest(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("z.txt", "aaaa\nbbbb\ncccc\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := env.EditFile("z.txt", "qqqqqqqqzzzzzzzz", "X", false)
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if strings.Contains(err.Error(), "nearest text") {
		t.Fatalf("should not surface a nearest region for a wholly-dissimilar string: %v", err)
	}
	if !strings.Contains(err.Error(), "old_string not found") {
		t.Fatalf("expected 'old_string not found', got %v", err)
	}
}

func TestEditFile_NonUnique_WithoutReplaceAll(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("dup.txt", "dup\ndup\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := env.EditFile("dup.txt", "dup", "X", false)
	if err == nil || !strings.Contains(err.Error(), "not unique") {
		t.Fatalf("expected 'not unique' error, got %v", err)
	}
}

func TestEditFile_ReplaceAll(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("all.txt", "x\nx\nx\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err := env.EditFile("all.txt", "x", "Y", true)
	if err != nil {
		t.Fatalf("EditFile replaceAll: %v", err)
	}
	if !strings.Contains(res, "3 replacements") {
		t.Fatalf("expected 3 replacements, got %q", res)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "all.txt"))
	if string(b) != "Y\nY\nY\n" {
		t.Fatalf("replaceAll result = %q", string(b))
	}
}

func TestLineSimilarity_Cases(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want float64
	}{
		{"the quick brown fox", "quick brown", 1},
		{"", "abc", 0},
		{"abc", "", 0},
		{"a b c", "c d", 0.25},
		{"a b", "c d", 0},
	} {
		if got := lineSimilarity(tc.a, tc.b); got != tc.want {
			t.Fatalf("lineSimilarity(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// --- WriteFile / EditFile fault arms -------------------------------------

// faultOnly returns a schedule that faults exactly operation index k and lets
// every other op proceed. trip() faults when the plan byte % 4 == 0, so 0x01
// is a pass and 0x00 is a fault.
func faultOnly(k int) *fault.Schedule {
	plan := bytes.Repeat([]byte{0x01}, 64)
	plan[k%64] = 0x00
	return fault.FromBytes(plan)
}

// faultFsEnv builds an env over a MemMapFs whose RootDir already exists (created
// before wrapping so the setup ops are not counted by the schedule).
func faultFsEnv(t *testing.T, plan *fault.Schedule, seed map[string]string) *LocalExecutionEnvironment {
	t.Helper()
	base := afero.NewMemMapFs()
	root := "/root"
	if err := base.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range seed {
		if err := afero.WriteFile(base, filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(root).SetFs(fault.FS(base, plan))
	return env
}

func TestWriteFile_FaultArms(t *testing.T) {
	// Over a window of single-op faults, WriteFile must surface an error. The
	// first op is now the dead-anchor guard's Stat(RootDir); the next is
	// MkdirAll and the following ones are the OpenFile/Write of the content
	// write. Faulting any of them must make WriteFile error.
	firstErr := false
	laterErr := false
	for k := range 6 {
		env := faultFsEnv(t, faultOnly(k), nil)
		_, err := env.WriteFile("out.txt", "hello")
		if k == 0 && err != nil {
			firstErr = true
		}
		if k > 0 && err != nil {
			laterErr = true
		}
	}
	if !firstErr {
		t.Fatal("faulting the first op (MkdirAll) should make WriteFile error")
	}
	if !laterErr {
		t.Fatal("faulting a later op (content write) should make WriteFile error")
	}

	// Sanity: with no faults WriteFile succeeds.
	env := faultFsEnv(t, fault.FromBytes(bytes.Repeat([]byte{0x01}, 8)), nil)
	if _, err := env.WriteFile("out.txt", "hello"); err != nil {
		t.Fatalf("fault-free WriteFile should succeed: %v", err)
	}
}

func TestEditFile_ReadFaultAndWriteFault(t *testing.T) {
	// Faulting the first op fails the read; faulting a later op (after the read
	// completes) fails the final write. Both are distinct error branches.
	seed := map[string]string{"e.txt": "needle\n"}

	// Read fault: first op is the ReadFile Open.
	envRead := faultFsEnv(t, faultOnly(0), seed)
	if _, err := envRead.EditFile("e.txt", "needle", "X", false); err == nil {
		t.Fatal("faulting the read op should make EditFile error")
	}

	// Write fault: scan later ops for one where the read succeeds but the write
	// fails. A successful read leaves the file unmodified only if the write also
	// fails, so an error at a later index exercises the final-write branch.
	writeErr := false
	for k := 1; k < 8; k++ {
		env := faultFsEnv(t, faultOnly(k), seed)
		if _, err := env.EditFile("e.txt", "needle", "X", false); err != nil {
			writeErr = true
			break
		}
	}
	if !writeErr {
		t.Fatal("faulting a later op should make EditFile's final write error")
	}
}

func TestResolveWrite_Empty(t *testing.T) {
	env := faultFsEnv(t, nil, nil)
	if _, err := env.WriteFile("", "x"); err == nil || !strings.Contains(err.Error(), "empty path") {
		t.Fatalf("empty path: expected 'empty path' error, got %v", err)
	}
}

// --- ListDirectory -------------------------------------------------------

func TestListDirectory_NonExistentPath(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if _, err := env.ListDirectory("does/not/exist", 1); err == nil {
		t.Fatal("expected error listing a non-existent path")
	}
}

// --- cheap one-liners ----------------------------------------------------

func TestPlatform(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	got := env.Platform()
	// The mapping is total; on this Linux host it must be "linux".
	want := "linux"
	switch runtime.GOOS {
	case "darwin":
		want = "darwin"
	case "windows":
		want = "windows"
	}
	if got != want {
		t.Fatalf("Platform() = %q, want %q", got, want)
	}
}

func TestFileExists(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	writeTestFile(t, filepath.Join(dir, "here.txt"), "x")
	if !env.FileExists("here.txt") {
		t.Fatal("FileExists should report true for an existing file")
	}
	if env.FileExists("nope.txt") {
		t.Fatal("FileExists should report false for a missing file")
	}
}

func TestDetectImageFormat(t *testing.T) {
	tests := []struct {
		name string
		path string
		data []byte
		want string
	}{
		{name: "png magic bytes", path: "blob.dat", data: []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, want: "png"},
		{name: "jpeg magic bytes", path: "blob.dat", data: []byte{0xFF, 0xD8, 0xFF, 0x00}, want: "jpeg"},
		{name: "gif89a magic bytes", path: "blob.dat", data: []byte("GIF89a---"), want: "gif"},
		{name: "gif87a magic bytes", path: "blob.dat", data: []byte("GIF87a---"), want: "gif"},
		{name: "bmp magic bytes", path: "blob.dat", data: []byte("BMbinary"), want: "bmp"},
		{name: "webp magic bytes", path: "blob.dat", data: []byte("RIFF\x04\x00\x00\x00WEBP"), want: "webp"},
		{name: "tiff little-endian magic bytes", path: "blob.dat", data: []byte{'I', 'I', 0x2a, 0x00}, want: "tiff"},
		{name: "tiff big-endian magic bytes", path: "blob.dat", data: []byte{'M', 'M', 0x00, 0x2a}, want: "tiff"},
		{name: "non-image payload", path: "blob.dat", data: []byte("not an image at all"), want: ""},
		{name: "unsupported svg extension", path: "drawing.svg", data: []byte("unsupported image payload"), want: ""},
		{name: "unsupported ico extension", path: "favicon.ico", data: []byte("unsupported image payload"), want: ""},
		{name: "tif extension", path: "frame.tif", data: []byte("short fixture"), want: "tiff"},
		{name: "tiff extension", path: "frame.tiff", data: []byte("short fixture"), want: "tiff"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectImageFormat(tc.path, tc.data); got != tc.want {
				t.Fatalf("detectImageFormat(%q, %q) = %q, want %q", tc.path, tc.data, got, tc.want)
			}
		})
	}
}

// Regression tests for issue #2375: directory pagination happened after an
// unbounded, uncancellable walk. The list_dir walk must be context-aware,
// bounded by an operation/entry budget shared with glob's GlobBudget
// machinery, and honest about partial totals: it stops once it has collected
// enough entries to answer the requested page (plus one, so it can tell that
// more exist) instead of enumerating the whole requested subtree first, and
// reports the cap it stopped at through TruncatedAt.
//
// Both arms are pinned here: the unconfined walk (local_search.go, reading raw OS
// paths through the bounded chunked reader) and the confined fd-anchored
// walk (securepath_fdops_unix.go). The legacy ListDirectory remains the oracle
// for completed walks: it is pinned by the existing tests and the fuzz
// oracles, so exact prefix equality against it proves the budgeted walk emits
// the same canonical listing, just stopping earlier.

// envArm is one implementation a folded plain/sandboxed pair pins: the name
// its subtest carries and the environment it builds.
type envArm struct {
	name  string
	build func(*testing.T) (*LocalExecutionEnvironment, string)
}

func plainEnvArm() envArm {
	return envArm{"plain", func(t *testing.T) (*LocalExecutionEnvironment, string) {
		root := t.TempDir()
		return NewLocalExecutionEnvironment(root), root
	}}
}

func sandboxedEnvArm() envArm {
	return envArm{"sandboxed", func(t *testing.T) (*LocalExecutionEnvironment, string) {
		env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
		return env, worktree
	}}
}

// envArms returns the plain and sandboxed environments a folded test runs its
// body against.
func envArms() []envArm {
	return []envArm{plainEnvArm(), sandboxedEnvArm()}
}

// stubMaxListDirWalkEntries lowers the entry-visit cap of one list_dir walk
// for a test and restores it when the test ends, so a truncation case does
// not need a tree as large as the production cap. Not parallel: package
// variable.
func stubMaxListDirWalkEntries(t *testing.T, n int) {
	t.Helper()
	orig := maxListDirWalkEntries
	maxListDirWalkEntries = n
	t.Cleanup(func() { maxListDirWalkEntries = orig })
}

// writeListDirTree writes a two-file, six-subdirectory tree into root:
// top1.txt and top2.txt at the root, and dir00..dir05 each holding leaf.md
// and leaf.txt — 7 directories and 20 entries in all, so a paged walk's
// stopping points sit far from the completed-walk control run.
func writeListDirTree(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{"top1.txt", "top2.txt"} {
		writeTestFile(t, filepath.Join(root, name), "x")
	}
	for i := range 6 {
		dir := filepath.Join(root, fmt.Sprintf("dir%02d", i))
		mkdirAll(t, dir)
		for _, name := range []string{"leaf.md", "leaf.txt"} {
			writeTestFile(t, filepath.Join(dir, name), "x")
		}
	}
}

// writeListDirFlat writes n leaf%03d.txt files into root, so a per-directory
// budget shrunk for a test has a directory larger than it.
func writeListDirFlat(t *testing.T, root string, n int) {
	t.Helper()
	for i := range n {
		writeTestFile(t, filepath.Join(root, fmt.Sprintf("leaf%03d.txt", i)), "x")
	}
}

func listDirTreeFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeListDirTree(t, root)
	return root
}

// writeListDirChain nests n one-directory levels (d01..d0n) under root, each
// holding one f.txt, so a depth clamp has an observable boundary: a walk
// capped at k levels stops inside the chain rather than at its natural end.
func writeListDirChain(t *testing.T, root string, n int) {
	t.Helper()
	dir := root
	for i := 1; i <= n; i++ {
		dir = filepath.Join(dir, fmt.Sprintf("d%02d", i))
		mkdirAll(t, dir)
		writeTestFile(t, filepath.Join(dir, "f.txt"), "x")
	}
}

// TestListDirBudgetCompletesASmallDirectoryExactlyLikeTheLegacyWalk pins the
// acceptance case that a normal small directory behaves exactly as today:
// with a budget generous enough to let the walk finish, the budgeted listing
// is entry-for-entry the legacy ListDirectory's — same names, sizes, mod
// times, type flags — and no truncation is reported.
func TestListDirBudgetCompletesASmallDirectoryExactlyLikeTheLegacyWalk(t *testing.T) {
	t.Parallel()
	root := listDirTreeFixture(t)
	env := NewLocalExecutionEnvironment(root)

	legacy, err := env.ListDirectory(root, 4)
	if err != nil {
		t.Fatalf("legacy ListDirectory: %v", err)
	}
	budget := NewDirListBudget(0, 1000, 0)
	got, err := env.ListDirectoryWithBudget(t.Context(), root, 4, budget)
	if err != nil {
		t.Fatalf("budgeted walk over a small tree: %v", err)
	}
	if !slices.Equal(got, legacy) {
		t.Fatalf("budgeted walk = %v, want exactly the legacy listing %v", got, legacy)
	}
	if budget.TruncatedAt() != 0 {
		t.Fatalf("a walk that enumerated the whole tree reported truncatedAt=%d, want 0", budget.TruncatedAt())
	}
}

// TestListDirBudgetWalkStopsOnceThePageIsFull is the issue's limit=1
// regression proof for both arms: the walk must stop once it has collected
// enough entries to answer the page — one page entry plus the one that proves
// more exist — rather than enumerating the whole subtree. The budget reports
// directory listings: a completed walk over this fixture lists all 7
// directories, a limit=1 page must stop after 2 (the root and the first
// subdirectory) holding the exact legacy prefix.
func TestListDirBudgetWalkStopsOnceThePageIsFull(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			env, root := arm.build(t)
			writeListDirTree(t, root)
			legacy, err := env.ListDirectory(root, 4)
			if err != nil {
				t.Fatalf("legacy ListDirectory: %v", err)
			}

			controlBudget := NewDirListBudget(0, 1000, 0)
			if _, err := env.ListDirectoryWithBudget(t.Context(), root, 4, controlBudget); err != nil {
				t.Fatalf("control run: %v", err)
			}
			if controlBudget.listings != 7 {
				t.Fatalf("control run made %d listings, want 7 (every directory in the fixture)", controlBudget.listings)
			}

			budget := NewDirListBudget(0, 1, 0)
			got, err := env.ListDirectoryWithBudget(t.Context(), root, 4, budget)
			if err != nil {
				t.Fatalf("limit=1 page: %v", err)
			}
			if len(got) != 2 {
				t.Fatalf("limit=1 walk collected %d entries, want 2 (the page entry plus the one that proves more exist)", len(got))
			}
			if !slices.Equal(got, legacy[:2]) {
				t.Fatalf("limit=1 walk = %v, want the legacy prefix %v", got, legacy[:2])
			}
			if budget.TruncatedAt() != 2 {
				t.Fatalf("limit=1 walk reported truncatedAt=%d, want 2", budget.TruncatedAt())
			}
			if budget.HitWalkCap() {
				t.Fatal("limit=1 walk reported HitWalkCap()=true, want false")
			}
			if budget.listings != 2 {
				t.Fatalf("limit=1 walk listed %d directories, want 2 (the root and the first subdirectory)", budget.listings)
			}
			if budget.listings >= controlBudget.listings {
				t.Fatalf("limit=1 walk listed %d directories, want fewer than the completed walk's %d", budget.listings, controlBudget.listings)
			}
		})
	}
}

// TestListDirBudgetPagesCoherentlyAcrossCalls pins the partial-total contract:
// every page is a prefix of the one canonical listing — the exhaustive walk
// an unbounded list_dir would have produced — extended only as far as that
// page's need, so consecutive pages hand the model consecutive slices without
// gaps or repeats. The final page completes the walk and reports no
// truncation.
func TestListDirBudgetPagesCoherentlyAcrossCalls(t *testing.T) {
	t.Parallel()
	root := listDirTreeFixture(t)
	env := NewLocalExecutionEnvironment(root)
	legacy, err := env.ListDirectory(root, 4)
	if err != nil {
		t.Fatalf("legacy ListDirectory: %v", err)
	}
	for _, page := range []struct{ offset, limit int }{
		{0, 3}, {3, 3}, {6, 3}, {9, 3}, {12, 3}, {15, 3}, {18, 3},
	} {
		budget := NewDirListBudget(page.offset, page.limit, 0)
		got, err := env.ListDirectoryWithBudget(t.Context(), root, 4, budget)
		if err != nil {
			t.Fatalf("page (offset=%d, limit=%d): %v", page.offset, page.limit, err)
		}
		end := min(page.offset+page.limit+1, len(legacy))
		if !slices.Equal(got, legacy[page.offset:end]) {
			t.Fatalf("page (offset=%d, limit=%d) = %v, want the canonical listing's window %v", page.offset, page.limit, got, legacy[page.offset:end])
		}
		wantTruncatedAt := 0
		if end < len(legacy) {
			wantTruncatedAt = end
		}
		if budget.TruncatedAt() != wantTruncatedAt {
			t.Fatalf("page (offset=%d, limit=%d) reported truncatedAt=%d, want %d", page.offset, page.limit, budget.TruncatedAt(), wantTruncatedAt)
		}
		if wantTruncatedAt == 0 && budget.Visited() != len(legacy) {
			t.Fatalf("completed page (offset=%d, limit=%d) visited %d entries, want the subtree's exhaustive %d", page.offset, page.limit, budget.Visited(), len(legacy))
		}
	}
}

// TestListDirBudgetWalkStopsOnMidWalkCancellation is the issue's cancellation
// regression proof for both arms: cancelling the context mid-walk must abort
// the traversal and surface the cancellation, not let the walk run to
// completion. The budget's onListing hook cancels on the second listing,
// after the walk has already collected the root's entries. The budget's
// attempt count must stay at two: a walker that only notices cancellation when
// the reader refuses would still charge a third attempt before that refusal.
func TestListDirBudgetWalkStopsOnMidWalkCancellation(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			env, root := arm.build(t)
			writeListDirTree(t, root)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			budget := NewDirListBudget(0, 1000, 0)
			budget.onListing = func() {
				if budget.listings == 2 {
					cancel()
				}
			}
			entries, err := env.ListDirectoryWithBudget(ctx, root, 4, budget)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("mid-walk cancellation = (%v, %v), want context.Canceled", entries, err)
			}
			if budget.glob.listings != 2 {
				t.Fatalf("walk attempted %d listings after cancellation, want 2", budget.glob.listings)
			}
		})
	}
}

// TestListDirBudgetWalkClampsRequestedDepth pins the depth bound on both arms:
// depth is model-supplied and previously unbounded, so the budgeted walk clamps
// it to MaxListDirDepth — a depth of 1000 over a 24-level chain returns exactly
// the depth-16 listing, and depth <= 0 still means 1 as the legacy walk treats
// it.
func TestListDirBudgetWalkClampsRequestedDepth(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			env, root := arm.build(t)
			writeListDirChain(t, root, 24)

			want, err := env.ListDirectory(root, MaxListDirDepth)
			if err != nil {
				t.Fatalf("legacy walk at the clamp: %v", err)
			}
			got, err := env.ListDirectoryWithBudget(t.Context(), root, 1000, NewDirListBudget(0, 1000, 0))
			if err != nil {
				t.Fatalf("budgeted walk at depth 1000: %v", err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("depth 1000 = %d entries, want the clamped depth-%d listing of %d", len(got), MaxListDirDepth, len(want))
			}
			unclamped, err := env.ListDirectory(root, 24)
			if err != nil {
				t.Fatalf("legacy walk past the clamp: %v", err)
			}
			if slices.Equal(got, unclamped) {
				t.Fatalf("depth 1000 walked past the clamp: %d entries, same as the full depth-24 chain", len(got))
			}
			shallow, err := env.ListDirectory(root, 1)
			if err != nil {
				t.Fatalf("legacy shallow walk: %v", err)
			}
			zeroDepth, err := env.ListDirectoryWithBudget(t.Context(), root, 0, NewDirListBudget(0, 1000, 0))
			if err != nil {
				t.Fatalf("budgeted walk at depth 0: %v", err)
			}
			if !slices.Equal(zeroDepth, shallow) {
				t.Fatalf("depth 0 = %v, want the legacy depth-1 listing %v", zeroDepth, shallow)
			}
		})
	}
}

// TestListDirBudgetStopsAtTheWalkEntriesCap pins the walk's own ceiling: a
// caller asking for an enormous page must not get an unbounded walk — the
// page need is clamped to the walk's entry-visit cap, which reports through
// TruncatedAt exactly like a page-sized need does.
func TestListDirBudgetStopsAtTheWalkEntriesCap(t *testing.T) {
	stubMaxListDirWalkEntries(t, 6)
	root := listDirTreeFixture(t)
	env := NewLocalExecutionEnvironment(root)
	legacy, err := env.ListDirectory(root, 4)
	if err != nil {
		t.Fatalf("legacy ListDirectory: %v", err)
	}
	budget := NewDirListBudget(0, 1000, 0)
	got, err := env.ListDirectoryWithBudget(t.Context(), root, 4, budget)
	if err != nil {
		t.Fatalf("capped walk: %v", err)
	}
	if len(got) != 6 || budget.TruncatedAt() != 6 {
		t.Fatalf("walk with limit 1000 against a cap of 6 = (%d entries, truncatedAt=%d), want (6, 6)", len(got), budget.TruncatedAt())
	}
	if !slices.Equal(got, legacy[:6]) {
		t.Fatalf("capped walk = %v, want the legacy prefix %v", got, legacy[:6])
	}
	if !budget.HitWalkCap() {
		t.Fatal("walk clamped by maxListDirWalkEntries reported HitWalkCap()=false, want true")
	}

	pageBudget := NewDirListBudget(0, 2, 0)
	if _, err := env.ListDirectoryWithBudget(t.Context(), root, 4, pageBudget); err != nil {
		t.Fatalf("limit=2 walk: %v", err)
	}
	if pageBudget.TruncatedAt() != 3 || pageBudget.HitWalkCap() {
		t.Fatalf("limit=2 walk = (truncatedAt=%d, hitWalkCap=%t), want (3, false)", pageBudget.TruncatedAt(), pageBudget.HitWalkCap())
	}

	charRoot := t.TempDir()
	listDirCharWindowFixture(t, charRoot, 10)
	charEnv := NewLocalExecutionEnvironment(charRoot)
	charBudget := NewDirListBudget(0, 1000, 100)
	if _, err := charEnv.ListDirectoryWithBudget(t.Context(), charRoot, 2, charBudget); err != nil {
		t.Fatalf("char-budgeted walk: %v", err)
	}
	if charBudget.TruncatedAt() != 5 || charBudget.HitWalkCap() {
		t.Fatalf("char-budgeted walk = (truncatedAt=%d, hitWalkCap=%t), want (5, false)", charBudget.TruncatedAt(), charBudget.HitWalkCap())
	}
}

// TestListDirBudgetConstructorClampsOffsetAndLimit pins the arithmetic that
// turns a page request into the walk's skip and window: the offset is
// charged-and-discarded prefix however deep it is, the retained window is
// limit+1 clamped to the walk's cap, and no model-supplied extreme overflows
// either.
func TestListDirBudgetConstructorClampsOffsetAndLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		offset, limit, charBudget   int
		wantSkip, wantWindow, wantC int
	}{
		{offset: 0, limit: 1, wantSkip: 0, wantWindow: 2},
		{offset: -5, limit: 0, wantSkip: 0, wantWindow: 2},
		{offset: 4, limit: 2, wantSkip: 4, wantWindow: 3},
		{offset: 0, limit: maxListDirWalkEntries, wantSkip: 0, wantWindow: maxListDirWalkEntries},
		{offset: maxListDirWalkEntries - 2, limit: 5, wantSkip: maxListDirWalkEntries - 2, wantWindow: 6},
		{offset: maxListDirWalkEntries, limit: 5, wantSkip: maxListDirWalkEntries, wantWindow: 6},
		{offset: math.MaxInt, limit: math.MaxInt, wantSkip: math.MaxInt, wantWindow: maxListDirWalkEntries},
		{offset: 0, limit: 1, charBudget: -7, wantSkip: 0, wantWindow: 2, wantC: 0},
	} {
		b := NewDirListBudget(tc.offset, tc.limit, tc.charBudget)
		if b.skip != tc.wantSkip || b.window != tc.wantWindow || b.charBudget != tc.wantC {
			t.Fatalf("NewDirListBudget(offset=%d, limit=%d, charBudget=%d) = (skip=%d, window=%d, charBudget=%d), want (%d, %d, %d)",
				tc.offset, tc.limit, tc.charBudget, b.skip, b.window, b.charBudget, tc.wantSkip, tc.wantWindow, tc.wantC)
		}
	}
}

// TestListDirBudgetRefusesOversizedDirectory pins the per-directory bound on
// both arms: one directory too large to materialize is refused through the
// same globBudgetError glob raises, visibly, rather than read whole.
func TestListDirBudgetRefusesOversizedDirectory(t *testing.T) {
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			stubMaxGlobDirEntries(t, 10)
			env, root := arm.build(t)
			writeListDirFlat(t, root, 30)
			entries, err := env.ListDirectoryWithBudget(t.Context(), root, 1, NewDirListBudget(0, 1000, 0))
			refusal, refused := errors.AsType[*globBudgetError](err)
			if !refused {
				t.Fatalf("listing a 30-entry directory against a per-directory budget of 10 = (%d entries, %v), want a *globBudgetError", len(entries), err)
			}
			if refusal.op != "list_dir" || refusal.kind != budgetEntries {
				t.Fatalf("refusal = (op=%q, kind=%v), want (list_dir, budgetEntries)", refusal.op, refusal.kind)
			}
		})
	}
}

// TestListDirBudgetRefusalAdviceNamesTheListDirLever pins the refusal's
// model-facing advice: a list_dir call has no pattern to tighten and no
// .gitignore to read, so its lever must be the path or the depth, not the
// glob "pattern" advice that would otherwise leak into list_dir's errors.
func TestListDirBudgetRefusalAdviceNamesTheListDirLever(t *testing.T) {
	t.Parallel()
	entries := &globBudgetError{op: "list_dir", kind: budgetEntries}
	if entries.entryAdvice() == (&globBudgetError{op: "glob", kind: budgetEntries}).entryAdvice() {
		t.Fatalf("entryAdvice collapsed the list_dir/glob distinction: list_dir cannot spell a pattern that lists less, so it needs its own lever")
	}
	listings := &globBudgetError{op: "list_dir", kind: budgetListings}
	if listings.advice() == (&globBudgetError{op: "glob", kind: budgetListings}).advice() {
		t.Fatalf("advice collapsed the list_dir/glob distinction: a list_dir call has no pattern to narrow")
	}
}

// TestListDirListingNameIsTheSlashKeyTheAncestorLogicRecognizes pins the
// budget-key half of the walk's accounting: the name a listing is charged
// under must be the slash-separated form isGlobWalkAncestor matches on, with
// the walk's root charging as "." — the ancestor of everything. The
// Windows-native half of the contract (a relPrefix like "a\b" crossing
// through filepath.ToSlash into "a/b" for the key alone) is the windows
// crossbuild's to compile and a Windows runner's to execute; a non-Windows
// runner never produces a backslashed prefix to feed it.
func TestListDirListingNameIsTheSlashKeyTheAncestorLogicRecognizes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ relPrefix, want string }{
		{"", "."},
		{"dir00", "dir00"},
		{"dir00/leaf.md", "dir00/leaf.md"},
	} {
		if got := listDirListingName(tc.relPrefix); got != tc.want {
			t.Fatalf("listDirListingName(%q) = %q, want %q", tc.relPrefix, got, tc.want)
		}
	}
	if !isGlobWalkAncestor(listDirListingName(""), listDirListingName("dir00")) {
		t.Fatalf("the root's listing name %q must be an ancestor key of %q", listDirListingName(""), listDirListingName("dir00"))
	}
	if !isGlobWalkAncestor("dir00", listDirListingName("dir00/leaf.md")) {
		t.Fatalf("the nested listing name %q lost its ancestor %q", listDirListingName("dir00/leaf.md"), "dir00")
	}
}

// TestSandboxedListDirBudgetMatchesTheLegacyWalkExactly pins the confined
// arm's parity: with a budget generous enough to finish, the fd-anchored
// budgeted walk preserves the legacy walk's semantics exactly — masked
// subtrees skipped, symlinks reported but never descended, sizes and mod
// times resolved beneath the directory fd.
func TestSandboxedListDirBudgetMatchesTheLegacyWalkExactly(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
	vault := filepath.Join(home, "vault")
	mkdirAll(t, vault)
	writeTestFile(t, filepath.Join(vault, "secret.txt"), "x")
	for _, rel := range []string{"project/keep.txt", "project/sub/x.txt", "project/sub/.hidden/y.txt", "project/.dotfile"} {
		path := filepath.Join(home, filepath.FromSlash(rel))
		mkdirAll(t, filepath.Dir(path))
		writeTestFile(t, path, "x")
	}
	if err := os.Symlink(filepath.Join(worktree, "keep.txt"), filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}

	legacy, err := env.ListDirectory(home, 3)
	if err != nil {
		t.Fatalf("legacy confined walk: %v", err)
	}
	budget := NewDirListBudget(0, 1000, 0)
	got, err := env.ListDirectoryWithBudget(t.Context(), home, 3, budget)
	if err != nil {
		t.Fatalf("budgeted confined walk: %v", err)
	}
	if !slices.Equal(got, legacy) {
		t.Fatalf("budgeted confined walk = %v, want exactly the legacy confined listing %v", got, legacy)
	}
	if budget.TruncatedAt() != 0 {
		t.Fatalf("a confined walk that enumerated the whole tree reported truncatedAt=%d, want 0", budget.TruncatedAt())
	}
	for _, e := range got {
		if strings.HasPrefix(e.Name, "vault") {
			t.Fatalf("masked subtree leaked into the confined listing: %q", e.Name)
		}
	}
}

// TestListDirBudgetMissingRootErrorNamesPath pins the fix-round finding for
// #2375 on both arms: a root-listing failure must name the requested path. The
// first budgeted walk was fs-rooted and reported "open .: no such file or
// directory", which told the model nothing about which of its paths was wrong;
// the walk now reads absolute OS paths, whose listing errors name the path
// exactly the legacy walk's raw paths did. The confined arm wraps the
// resolver's bare errno with the requested path, matching the unconfined arm's
// message shape. The underlying error (here fs.ErrNotExist) must stay
// preserved for errors.Is.
func TestListDirBudgetMissingRootErrorNamesPath(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			const missing = "/definitely-not-here-xyz"
			env, _ := arm.build(t)

			_, err := env.ListDirectoryWithBudget(t.Context(), missing, 1, NewDirListBudget(0, 1000, 0))
			if err == nil {
				t.Fatal("listing a missing directory succeeded")
			}
			var perr *fs.PathError
			if !errors.As(err, &perr) || perr.Path != missing {
				t.Fatalf("missing-root error = %q, want a *fs.PathError naming the requested path %q", err, missing)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("missing-root error = %q, want fs.ErrNotExist preserved through the rewritten path", err)
			}
		})
	}
}

// TestListDirBudgetRootErrorMatchesTheLegacyWalk pins the unconfined arm's
// exact error-text parity with the legacy walk on a missing root: the budgeted
// walk reads the same raw OS paths, so its root error is the legacy walk's
// error text. The confined arm's legacy walk returns the resolver's bare
// errno, which the budgeted walk wraps with the requested path, so only the
// unconfined arm has a legacy error text to match.
func TestListDirBudgetRootErrorMatchesTheLegacyWalk(t *testing.T) {
	t.Parallel()
	const missing = "/definitely-not-here-xyz"
	env, _ := plainEnvArm().build(t)

	_, err := env.ListDirectoryWithBudget(t.Context(), missing, 1, NewDirListBudget(0, 1000, 0))
	if err == nil {
		t.Fatal("listing a missing directory succeeded")
	}
	_, legacyErr := env.ListDirectory(missing, 1)
	if legacyErr == nil || err.Error() != legacyErr.Error() {
		t.Fatalf("missing-root error = %q, want exactly the legacy walk's %q", err, legacyErr)
	}
}

// TestListDirBudgetServesPagePastTheWalkEntriesCap pins the deep-offset half
// of the window contract for both arms: the walk's entry cap bounds what is
// RETAINED — the page window — not what is visited, so the offset prefix is
// charged and discarded instead of clamping the walk short of the page. A flat
// directory bigger than a shrunk cap must still answer a page from beyond the
// cap.
func TestListDirBudgetServesPagePastTheWalkEntriesCap(t *testing.T) {
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			stubMaxListDirWalkEntries(t, 6)
			env, root := arm.build(t)
			writeListDirFlat(t, root, 20)
			legacy, err := env.ListDirectory(root, 1)
			if err != nil {
				t.Fatalf("legacy ListDirectory: %v", err)
			}

			budget := NewDirListBudget(8, 1, 0) // offset past the shrunk cap of 6
			got, err := env.ListDirectoryWithBudget(t.Context(), root, 1, budget)
			if err != nil {
				t.Fatalf("offset-past-the-cap page: %v", err)
			}
			if len(got) != 2 {
				t.Fatalf("offset-past-the-cap page collected %d entries, want the page entry plus its lookahead (the prefix is charged, not held)", len(got))
			}
			if !slices.Equal(got, legacy[8:10]) {
				t.Fatalf("offset-past-the-cap page = %v, want the canonical listing's window %v", got, legacy[8:10])
			}
			if budget.TruncatedAt() != 10 {
				t.Fatalf("offset-past-the-cap page reported truncatedAt=%d, want 10 (the visit position where the walk stopped: 8 skipped plus the 2-entry window)", budget.TruncatedAt())
			}
		})
	}
}

// listDirCharWindowFixture builds the character-budget scenario: a root of
// eight short files followed by an oversized zz/ (bigCount files), with the
// plain files sorting first so a page that fills its character budget ends
// among them, the oversized directory still unvisited ahead.
func listDirCharWindowFixture(t *testing.T, root string, bigCount int) {
	t.Helper()
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt", "g.txt", "h.txt"} {
		writeTestFile(t, filepath.Join(root, name), "x")
	}
	zz := filepath.Join(root, "zz")
	mkdirAll(t, zz)
	for i := range bigCount {
		writeTestFile(t, filepath.Join(zz, fmt.Sprintf("f%03d.txt", i)), "x")
	}
}

// TestListDirBudgetStopsAtRenderedCharacterBudget pins the character half of
// the window contract on both arms: the walk must stop once the page's
// rendered size is full plus one lookahead, exactly where the rendered page
// will cut — so an oversized directory beyond the rendered page is never
// opened and cannot fail a call whose page is already complete.
func TestListDirBudgetStopsAtRenderedCharacterBudget(t *testing.T) {
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			stubMaxGlobDirEntries(t, 10)
			env, root := arm.build(t)
			listDirCharWindowFixture(t, root, 30)

			// Each 5-character name renders as 21 budgeted characters, so a
			// 100-character page fits four entries and retains the fifth as its
			// lookahead; zz/ sits beyond both and must never be opened.
			budget := NewDirListBudget(0, 1000, 100)
			got, err := env.ListDirectoryWithBudget(t.Context(), root, 2, budget)
			if err != nil {
				t.Fatalf("a page the character budget already filled must not be failed by the directory beyond it: %v", err)
			}
			if len(got) != 5 {
				t.Fatalf("character-budgeted walk collected %d entries, want the 4-entry page plus its lookahead", len(got))
			}
			if got[4].Name != "e.txt" {
				t.Fatalf("the character budget's lookahead = %q, want the 5th file", got[4].Name)
			}
			if budget.TruncatedAt() != 5 {
				t.Fatalf("character-budgeted walk reported truncatedAt=%d, want 5 (the visit position where the rendered page filled)", budget.TruncatedAt())
			}
			if budget.listings != 1 {
				t.Fatalf("the walk listed %d directories, want 1 (the root only; the oversized directory beyond the rendered page must not be opened)", budget.listings)
			}
		})
	}
}

// writeListDirBadName builds the non-UTF-8 scenario: a root holding plain.txt
// and a directory whose name contains a byte sequence that is a legal Linux
// filename but not valid UTF-8, which io/fs path validation rejects. The
// names are written through raw OS calls — os.Mkdir and os.WriteFile with the
// byte string — because fs helpers would refuse the name just as io/fs does.
func writeListDirBadName(t *testing.T, root string) {
	t.Helper()
	// "bad" plus one raw 0xff byte, built from a byte slice so the invalid
	// byte is spelled as a byte rather than an escape a reader must decode.
	badName := "bad" + string([]byte{0xff})
	bad := filepath.Join(root, badName)
	if err := os.Mkdir(bad, 0o755); err != nil {
		// The kernel itself refuses the name where the filesystem requires
		// UTF-8: macOS APFS rejects every invalid-UTF-8 filename with EILSEQ
		// ("illegal byte sequence"), at os.Mkdir and raw mkdir(2) alike. The
		// fixture cannot exist there, so the walk under test never runs; the
		// scenario is a Linux-host one (CI runs there). Skip rather than fail on
		// a host limitation — glob_budget_test.go skips the same way when the
		// platform will not create the name a fixture needs.
		t.Skipf("the filesystem refuses a non-UTF-8 name, so the fixture cannot exist: %v", err)
	}
	writeTestFile(t, filepath.Join(bad, "leaf.txt"), "x")
	writeTestFile(t, filepath.Join(root, "plain.txt"), "x")
}

// TestListDirBudgetListsNonUTF8DirectoryNames pins both arms: a recursive
// listing must traverse a directory whose name io/fs path validation rejects,
// exactly as the legacy walk's raw OS paths did, instead of failing the whole
// page on it. The confined arm reads through descriptors and openat with raw
// names and never consults io/fs path validation, so a non-UTF-8 name must
// list identically on both walks.
func TestListDirBudgetListsNonUTF8DirectoryNames(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			env, root := arm.build(t)
			writeListDirBadName(t, root)

			legacy, err := env.ListDirectory(root, 2)
			if err != nil {
				t.Fatalf("legacy walk over a non-UTF-8 name: %v", err)
			}
			got, err := env.ListDirectoryWithBudget(t.Context(), root, 2, NewDirListBudget(0, 1000, 0))
			if err != nil {
				t.Fatalf("a recursive listing must traverse a non-UTF-8 directory name the way the legacy walk does, not error on it: %v", err)
			}
			if !slices.Equal(got, legacy) {
				t.Fatalf("budgeted walk = %v, want exactly the legacy listing %v", got, legacy)
			}
			if !slices.ContainsFunc(got, func(e DirEntry) bool { return e.Name == "bad\xff" && e.IsDir }) {
				t.Fatalf("the non-UTF-8 directory is missing from the listing: %v", got)
			}
		})
	}
}

// listDirLookaheadFixture builds the reviewer's #2375 scenario: a root holding
// a.txt and b/, where b holds more files than the per-directory entry budget
// a test shrinks to. A page whose need is met at b — a.txt collected, b
// collected as the lookahead entry that proves more exist — still has b's
// listing ahead of it, so the walkers must stop before opening b rather than
// let its oversized listing fail a call whose page is already valid.
func listDirLookaheadFixture(t *testing.T, root string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, "a.txt"), "x")
	big := filepath.Join(root, "b")
	mkdirAll(t, big)
	for i := range 10 {
		writeTestFile(t, filepath.Join(big, fmt.Sprintf("f%02d.txt", i)), "x")
	}
}

// TestListDirBudgetKeepsPageWhenLookaheadDirectoryIsOversized pins the
// no-fail-closed half of the budget contract on both arms: once the page need
// is met, a subdirectory that would never be shown must not be opened either —
// an oversized one must not turn a valid page into a globBudgetError.
func TestListDirBudgetKeepsPageWhenLookaheadDirectoryIsOversized(t *testing.T) {
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			stubMaxGlobDirEntries(t, 5)
			env, root := arm.build(t)
			listDirLookaheadFixture(t, root)

			budget := NewDirListBudget(0, 1, 0) // need 2: the page entry plus the lookahead
			got, err := env.ListDirectoryWithBudget(t.Context(), root, 2, budget)
			if err != nil {
				t.Fatalf("a page already collected must not be failed by a lookahead directory: %v", err)
			}
			var names []string
			for _, e := range got {
				names = append(names, filepath.ToSlash(e.Name))
			}
			if want := []string{"a.txt", "b"}; !slices.Equal(names, want) {
				t.Fatalf("limit=1 page = %v, want %v", names, want)
			}
			if budget.TruncatedAt() != 2 {
				t.Fatalf("lookahead walk reported truncatedAt=%d, want 2", budget.TruncatedAt())
			}
			if budget.listings != 1 {
				t.Fatalf("the walk listed %d directories, want 1 (the root only; a need-met walk must not open the lookahead)", budget.listings)
			}
		})
	}
}

// TestFileStaterStatLstatRealpath pins the confined stat/lstat/realpath
// surface the run_code fs module rides on: facts follow read-class admission
// (relative paths resolve against the root), lstat reports symlinks while
// stat follows them, and realpath resolves to the cleaned absolute path.
func TestFileStaterStatLstatRealpath(t *testing.T) {
	t.Parallel()
	worktree := realTempDir(t)
	writeTestFile(t, filepath.Join(worktree, "f.txt"), "hello")
	env := NewLocalExecutionEnvironment(worktree)

	st, err := env.StatPath("f.txt")
	if err != nil {
		t.Fatalf("StatPath: %v", err)
	}
	if !st.IsRegular || st.IsDir || st.IsSymlink || st.Size != 5 {
		t.Fatalf("StatPath(f.txt) = %+v, want a 5-byte regular file", st)
	}

	if _, err := env.StatPath("missing.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatPath(missing) err = %v, want os.ErrNotExist", err)
	}

	if err := os.Symlink("f.txt", filepath.Join(worktree, "link.txt")); err != nil {
		t.Fatal(err)
	}
	lst, err := env.LstatPath("link.txt")
	if err != nil {
		t.Fatalf("LstatPath: %v", err)
	}
	if !lst.IsSymlink || lst.IsRegular {
		t.Fatalf("LstatPath(link) = %+v, want a symlink", lst)
	}
	fst, err := env.StatPath("link.txt")
	if err != nil || !fst.IsRegular {
		t.Fatalf("StatPath(link) = %+v err=%v, want the followed regular target", fst, err)
	}

	rp, err := env.RealpathPath("f.txt")
	if err != nil {
		t.Fatalf("RealpathPath: %v", err)
	}
	if want := filepath.Join(worktree, "f.txt"); rp != want {
		t.Fatalf("RealpathPath = %q, want %q", rp, want)
	}
	if _, err := env.RealpathPath("missing.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RealpathPath(missing) err = %v, want os.ErrNotExist", err)
	}
}

// symlinkedAncestorEnv builds a restricted sandbox whose granted root is
// reachable through both a canonical spelling and a symlinked ancestor, with
func symlinkedAncestorEnv(t *testing.T, rootDirViaLink bool) (*LocalExecutionEnvironment, string, string) {
	t.Helper()
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	mkdirAll(t, wtReal)
	writeTestFile(t, filepath.Join(wtReal, "f.txt"), "hi")
	mkdirAll(t, filepath.Join(wtReal, "a"))
	writeTestFile(t, filepath.Join(wtReal, "a", "f.txt"), "deep")
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	roots := []string{wtReal}
	rootDir := wtViaLink
	if rootDirViaLink {
		roots = []string{wtViaLink}
		rootDir = wtReal
	}
	env := NewLocalExecutionEnvironment(rootDir)
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  roots,
			WriteRoots: roots,
		},
	}
	t.Cleanup(env.Cleanup)
	return env, wtReal, wtViaLink
}

// TestFileStaterRecognizesGrantedRootBehindSymlinkedAncestor pins that the
// root itself answers stat/lstat/exists/realpath when the environment's
// RootDir and the policy roots spell the same directory through different
// ancestors: containment is judged with the same ancestor tolerance the read
// and write paths already use, so the root is not mistaken for an out-of-root
// target whose parent cannot be admitted.
func TestFileStaterRecognizesGrantedRootBehindSymlinkedAncestor(t *testing.T) {
	for _, viaLink := range []bool{false, true} {
		env, wtReal, wtViaLink := symlinkedAncestorEnv(t, viaLink)

		st, err := env.StatPath(".")
		if err != nil {
			t.Fatalf("StatPath(.): %v", err)
		}
		if !st.IsDir {
			t.Fatalf("StatPath(.) = %+v, want the granted root directory", st)
		}
		lst, err := env.LstatPath(".")
		if err != nil || !lst.IsDir {
			t.Fatalf("LstatPath(.) = %+v err=%v, want the granted root directory", lst, err)
		}
		if !env.FileExists(".") {
			t.Fatal("FileExists(.) = false, want true for the granted root")
		}
		rp, err := env.RealpathPath(".")
		if err != nil {
			t.Fatalf("RealpathPath(.): %v", err)
		}
		if rp != wtReal {
			t.Fatalf("RealpathPath(.) = %q, want the canonical spelling %q", rp, wtReal)
		}
		// An in-root file through the OTHER spelling stays reachable too.
		var viaOther string
		if viaLink {
			viaOther = filepath.Join(wtViaLink, "f.txt")
		} else {
			viaOther = filepath.Join(wtReal, "f.txt")
		}
		if _, err := env.StatPath(viaOther); err != nil {
			t.Fatalf("StatPath(%s): %v", viaOther, err)
		}
		// Descendant realpath through the symlinked spelling must still return the canonical path.
		for _, target := range []string{"a/f.txt", filepath.Join(wtViaLink, "a", "f.txt")} {
			got, err := env.RealpathPath(target)
			if err != nil {
				t.Fatalf("RealpathPath(%q) (viaLink=%v): %v", target, viaLink, err)
			}
			if want := filepath.Join(wtReal, "a", "f.txt"); got != want {
				t.Fatalf("RealpathPath(%q) (viaLink=%v) = %q, want canonical %q", target, viaLink, got, want)
			}
		}
	}
}

// TestFileStaterRealpathSandboxArmReturnsCleanedPath pins that a sandboxed
// realpath answers a cleaned path: the sandbox arm admits through root fds
// and never re-resolves the spelled text, so an absolute spelling carrying
// ".." or "." segments must be cleaned before admission and returned without
// them.
func TestFileStaterRealpathSandboxArmReturnsCleanedPath(t *testing.T) {
	env, wtReal, _ := symlinkedAncestorEnv(t, false)

	uncleaned := wtReal + "/a/../a/./f.txt"
	rp, err := env.RealpathPath(uncleaned)
	if err != nil {
		t.Fatalf("RealpathPath(uncleaned): %v", err)
	}
	if want := filepath.Join(wtReal, "a", "f.txt"); rp != want {
		t.Fatalf("RealpathPath(uncleaned) = %q, want %q", rp, want)
	}
}

// TestFileStaterRealpathPlainArmFailureIsNotANoentReport pins that a
// plain-arm realpath failure that is NOT a missing target (a symlink loop)
// never reports the target as absent: a loop means the entry exists, so a
// missing-target answer would misdirect the caller.
func TestFileStaterRealpathPlainArmFailureIsNotANoentReport(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	loop := filepath.Join(worktree, "loop")
	if err := os.Symlink("loop", loop); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(worktree)

	_, err := env.RealpathPath("loop")
	if err == nil {
		t.Fatal("RealpathPath(loop) succeeded, want the resolution failure")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RealpathPath(loop) err = %v, want a resolution failure that is not a missing-target report", err)
	}
}
