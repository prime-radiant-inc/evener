package execenv

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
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

func TestFilteredEnv_ExcludesSensitiveVars(t *testing.T) {
	t.Setenv("MY_API_KEY", "secret")
	t.Setenv("MY_SECRET", "secret2")
	env := filteredEnv(nil)
	for _, kv := range env {
		if strings.HasPrefix(kv, "MY_API_KEY=") || strings.HasPrefix(kv, "MY_SECRET=") {
			t.Fatalf("sensitive env var leaked: %q", kv)
		}
	}
	// sanity check: PATH should be present in most environments
	foundPath := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			foundPath = true
		}
	}
	if !foundPath {
		t.Fatalf("expected PATH to be present in filtered env")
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

func TestLocalExecutionEnvironment_WriteFile_AbsolutePathUnderRoot_Allowed(t *testing.T) {
	// Absolute paths that fall under RootDir are legitimate (some callers
	// and agents resolve paths to absolute form before invoking the tool).
	// Regression guard so the boundary check doesn't overreach.
	root := t.TempDir()
	env := NewLocalExecutionEnvironment(root)

	target := filepath.Join(root, "sub", "ok.txt")
	if _, err := env.WriteFile(target, "fine"); err != nil {
		t.Fatalf("WriteFile on absolute path under RootDir should succeed; err=%v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read-back: %v", err)
	}
	if string(got) != "fine" {
		t.Fatalf("content mismatch: got %q", string(got))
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

func TestReadFile_ImageReturnsBase64(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)

	// Write a minimal PNG (8-byte header is enough to detect).
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x01}
	if err := os.WriteFile(filepath.Join(dir, "test.png"), pngHeader, 0644); err != nil {
		t.Fatal(err)
	}

	result, err := env.ReadFile("test.png", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile for PNG should not error: %v", err)
	}
	if !strings.Contains(result, "base64") {
		t.Fatalf("expected base64 in output, got: %q", result)
	}
	if !strings.Contains(result, "image") {
		t.Fatalf("expected 'image' indicator in output, got: %q", result)
	}
	// Decode the base64 payload and verify the bytes match the original, so a
	// mutation that substitutes an invalid or empty payload is caught.
	_, rest, found := strings.Cut(result, "\n")
	if !found {
		t.Fatal("expected newline separating header from base64 payload")
	}
	b64 := strings.TrimSpace(rest)
	decoded, decErr := base64.StdEncoding.DecodeString(b64)
	if decErr != nil {
		t.Fatalf("base64 decode: %v", decErr)
	}
	if !bytes.Equal(decoded, pngHeader) {
		t.Fatalf("base64 round-trip mismatch: got %d bytes, want %d", len(decoded), len(pngHeader))
	}
}

func TestReadFile_TIFFReturnsBase64(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	tiffHeader := []byte{'I', 'I', 0x2a, 0x00, 0x08, 0x00, 0x00, 0x00}
	if err := os.WriteFile(filepath.Join(dir, "frame.data"), tiffHeader, 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := env.ReadFile("frame.data", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile for TIFF should not error: %v", err)
	}
	if !strings.HasPrefix(result, "[image: tiff,") {
		t.Fatalf("expected TIFF image result, got: %q", result)
	}
}

func TestReadFile_NonImageBinaryStillErrors(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)

	// Write a generic binary file (not an image).
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), []byte{0x00, 0x01, 0x02, 0x03}, 0644); err != nil {
		t.Fatal(err)
	}

	_, err := env.ReadFile("data.bin", nil, nil)
	if err == nil {
		t.Fatal("expected error for non-image binary file")
	}
	if !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected 'binary' in error message, got: %v", err)
	}
}

func TestReadFile_PDF_ReturnsBase64(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)

	// Write a minimal PDF (just the magic bytes + enough to be a real header).
	pdfData := []byte("%PDF-1.4 fake content\x00\x01\x02")
	if err := os.WriteFile(filepath.Join(dir, "invoice.pdf"), pdfData, 0644); err != nil {
		t.Fatal(err)
	}

	result, err := env.ReadFile("invoice.pdf", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile should not error for PDF: %v", err)
	}
	if !strings.HasPrefix(result, "[document:") {
		t.Fatalf("expected [document: prefix, got: %q", result[:min(len(result), 50)])
	}
	if !strings.Contains(result, "pdf") {
		t.Fatalf("expected 'pdf' in output, got: %q", result[:min(len(result), 80)])
	}
	// Verify the base64 round-trips.
	_, rest, found := strings.Cut(result, "\n")
	if !found {
		t.Fatal("expected newline separating header from base64")
	}
	b64 := strings.TrimSpace(rest)
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if !bytes.Equal(decoded, pdfData) {
		t.Fatalf("round-trip mismatch: got %d bytes, want %d", len(decoded), len(pdfData))
	}
}

func TestReadFile_PDF_DetectedByMagicBytes(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)

	// PDF magic bytes but without .pdf extension.
	pdfData := []byte("%PDF-1.7 some content\x00")
	if err := os.WriteFile(filepath.Join(dir, "mystery.dat"), pdfData, 0644); err != nil {
		t.Fatal(err)
	}

	result, err := env.ReadFile("mystery.dat", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile should detect PDF by magic bytes: %v", err)
	}
	if !strings.HasPrefix(result, "[document:") {
		t.Fatalf("expected [document: prefix, got: %q", result[:min(len(result), 50)])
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

func TestLocalExecutionEnvironment_ListDirectory_TypeFlags(t *testing.T) {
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

	ents, err := env.ListDirectory("", 1)
	if err != nil {
		t.Fatalf("ListDirectory: %v", err)
	}
	byName := map[string]DirEntry{}
	for _, e := range ents {
		byName[e.Name] = e
	}
	if e := byName["plain.txt"]; e.IsSymlink || e.IsExec {
		t.Fatalf("plain.txt = %+v, want neither symlink nor exec", e)
	}
	if e := byName["run.sh"]; !e.IsExec || e.IsSymlink {
		t.Fatalf("run.sh = %+v, want exec, not symlink", e)
	}
	if e := byName["link"]; !e.IsSymlink {
		t.Fatalf("link = %+v, want symlink", e)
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

func TestEnvVarPolicy_InheritNone(t *testing.T) {
	t.Setenv("EVENER_TEST_MARKER", "should_not_appear")

	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyNone

	ctx := context.Background()
	res, err := env.ExecCommand(ctx, "env", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	if strings.Contains(res.Stdout, "EVENER_TEST_MARKER=") {
		t.Fatal("inherit-none should not pass through parent env vars")
	}
	// PATH won't be inherited either (bash may set its own default)
	if strings.Contains(res.Stdout, "HOME=") {
		t.Fatal("inherit-none should not include HOME")
	}
}

func TestEnvVarPolicy_InheritNone_AllowsExtraVars(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyNone

	ctx := context.Background()
	extra := map[string]string{"MY_CUSTOM": "hello"}
	res, err := env.ExecCommand(ctx, "env", 5000, "", extra)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	if !strings.Contains(res.Stdout, "MY_CUSTOM=hello") {
		t.Fatal("inherit-none should still allow explicitly passed vars")
	}
}

func TestEnvVarPolicy_CoreOnly(t *testing.T) {
	t.Setenv("EVENER_TEST_MARKER", "should_not_appear")

	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyCoreOnly

	ctx := context.Background()
	res, err := env.ExecCommand(ctx, "env", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	out := res.Stdout
	if !strings.Contains(out, "PATH=") {
		t.Fatal("core-only should include PATH")
	}
	if !strings.Contains(out, "HOME=") {
		t.Fatal("core-only should include HOME")
	}
	if strings.Contains(out, "EVENER_TEST_MARKER=") {
		t.Fatal("core-only should not include arbitrary parent vars")
	}
}

func TestEnvVarPolicy_CoreOnly_AllowsExtraVars(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyCoreOnly

	ctx := context.Background()
	extra := map[string]string{"MY_CUSTOM": "hello"}
	res, err := env.ExecCommand(ctx, "env", 5000, "", extra)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	if !strings.Contains(res.Stdout, "MY_CUSTOM=hello") {
		t.Fatal("core-only should allow explicitly passed extra vars")
	}
}

func TestEnvVarPolicy_All(t *testing.T) {
	t.Setenv("MY_API_KEY", "secret123")

	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyAll

	ctx := context.Background()
	res, err := env.ExecCommand(ctx, "env", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	// All policy should include even sensitive vars that Default would filter
	if !strings.Contains(res.Stdout, "MY_API_KEY=secret123") {
		t.Fatal("all policy should include sensitive vars like API keys")
	}
}

func TestEnvVarPolicy_Default_FiltersSensitive(t *testing.T) {
	t.Setenv("MY_API_KEY", "secret123")
	t.Setenv("EVENER_TEST_MARKER", "should_appear")

	env := NewLocalExecutionEnvironment(t.TempDir())
	// EnvPolicy zero value is EnvPolicyDefault

	ctx := context.Background()
	res, err := env.ExecCommand(ctx, "env", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	if strings.Contains(res.Stdout, "MY_API_KEY=") {
		t.Fatal("default policy should filter sensitive vars")
	}
	if !strings.Contains(res.Stdout, "EVENER_TEST_MARKER=should_appear") {
		t.Fatal("default policy should pass through non-sensitive vars")
	}
}

func TestExecCommand_AddsVenvBinToPATH_WhenPresent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell/path semantics differ on windows")
	}

	dir := t.TempDir()
	venvBin := filepath.Join(dir, "venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}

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

func TestGrep_FallbackWithoutRipgrep(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\ngoodbye world\nhello again\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	// Test the native fallback directly
	result, err := env.grepNative(context.Background(), "hello", dir, "", false, 100, "")
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	if !strings.Contains(result, "hello.txt") {
		t.Fatalf("expected match in hello.txt, got: %q", result)
	}
	if !strings.Contains(result, "hello world") {
		t.Fatalf("expected 'hello world' in output, got: %q", result)
	}
}

func TestGrepNative_CaseInsensitiveAndGlob(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.go"), []byte("Hello World\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)

	// Case insensitive should match both files
	result, err := env.grepNative(context.Background(), "HELLO", dir, "", true, 100, "")
	if err != nil {
		t.Fatalf("case-insensitive: %v", err)
	}
	if !strings.Contains(result, "test.go") || !strings.Contains(result, "test.txt") {
		t.Fatalf("case-insensitive should match both files, got: %q", result)
	}

	// Glob filter should restrict to *.go only
	result, err = env.grepNative(context.Background(), "hello", dir, "*.go", false, 100, "")
	if err != nil {
		t.Fatalf("glob filter: %v", err)
	}
	if strings.Contains(result, "test.txt") {
		t.Fatalf("glob *.go should not match .txt, got: %q", result)
	}

	result, err = env.grepNative(context.Background(), "hello", dir, "*.{go,txt}", true, 100, "")
	if err != nil {
		t.Fatalf("brace glob filter: %v", err)
	}
	if !strings.Contains(result, "test.go") || !strings.Contains(result, "test.txt") {
		t.Fatalf("brace glob filter should match both files, got: %q", result)
	}
}

func TestGrepNative_SkipsHiddenDirs(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden", "secret.txt"), []byte("hello hidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "visible.txt"), []byte("hello visible\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	result, err := env.grepNative(context.Background(), "hello", dir, "", false, 100, "")
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	if strings.Contains(result, "secret.txt") {
		t.Fatalf("should skip hidden dirs, got: %q", result)
	}
	if !strings.Contains(result, "visible.txt") {
		t.Fatalf("should match visible.txt, got: %q", result)
	}
}

func TestGrepNative_SkipsBinaryFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "binary.bin"), []byte("hello\x00world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "text.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	result, err := env.grepNative(context.Background(), "hello", dir, "", false, 100, "")
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	if strings.Contains(result, "binary.bin") {
		t.Fatalf("should skip binary files, got: %q", result)
	}
	if !strings.Contains(result, "text.txt") {
		t.Fatalf("should match text.txt, got: %q", result)
	}
}

// A grep whose target is a single explicitly named file must format output the
// way ripgrep does for one file argument: no filename prefix on match, context,
// or count lines. Otherwise the tool's output differs between environments with
// and without rg on PATH (e.g. CI runners), breaking receipt replay parsing.
func TestGrepNative_SingleFileTargetOmitsFilenamePrefix(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "single.txt")
	if err := os.WriteFile(file, []byte("b1\nb2\nneedle one\na1\nx1\nx2\nb3\nneedle two\na2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(dir)

	content, err := env.grepNative(context.Background(), "needle", file, "", false, 100, "")
	if err != nil {
		t.Fatalf("content mode: %v", err)
	}
	if want := "3:needle one\n8:needle two"; content != want {
		t.Fatalf("content mode = %q, want %q", content, want)
	}

	withContext, err := env.grepNative(context.Background(), "needle", file, "", false, 100, "content", 1)
	if err != nil {
		t.Fatalf("context mode: %v", err)
	}
	if want := "2-b2\n3:needle one\n4-a1\n--\n7-b3\n8:needle two\n9-a2"; withContext != want {
		t.Fatalf("context mode = %q, want %q", withContext, want)
	}

	count, err := env.grepNative(context.Background(), "needle", file, "", false, 100, "count")
	if err != nil {
		t.Fatalf("count mode: %v", err)
	}
	if count != "2" {
		t.Fatalf("count mode = %q, want %q", count, "2")
	}
}

func TestGrepNative_ExplicitSymlinkRoots(t *testing.T) {
	root := t.TempDir()
	targetDir := filepath.Join(root, "target-dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(targetDir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("needle in target\n"), 0o644); err != nil {
		t.Fatal(err)
	}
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

func TestGrepNative_MaxResults(t *testing.T) {
	dir := t.TempDir()
	// Create file with many matching lines
	var content strings.Builder
	for range 20 {
		content.WriteString("match line\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "many.txt"), []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	result, err := env.grepNative(context.Background(), "match", dir, "", false, 5, "")
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	entries, notes := searchresult.Split(result)
	lines := strings.Split(entries, "\n")
	if len(lines) > 5 || notes != grepTruncationNote(5) {
		t.Fatalf("expected at most 5 results then the truncation note, got %q", result)
	}
	// Lower bound: a mutation returning "" would yield len==1 with lines[0]==""
	// and pass the upper-bound check above; pin that the result is non-empty.
	if len(lines) < 5 || (len(lines) == 1 && lines[0] == "") {
		t.Fatalf("expected 5 results, got %d: %q", len(lines), result)
	}
}

func TestGrepNative_InvalidRegex(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	_, err := env.grepNative(context.Background(), "[invalid", dir, "", false, 100, "")
	if err == nil {
		t.Fatal("expected error for invalid regex")
	}
	if !strings.Contains(err.Error(), "invalid regex") {
		t.Fatalf("expected 'invalid regex' error, got: %v", err)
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

// TestGrep_DashPrefixedPatternSearchesLiterally is an integration-level regression
// test: a pattern like "--font-size-body" must be searched literally rather than
// silently mis-parsed as a flag, through the real Grep entry point (which prefers
// ripgrep when present and falls back to the native walk otherwise — both paths
// are exercised depending on the test machine).
func TestGrep_DashPrefixedPatternSearchesLiterally(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "styles.css"), []byte("width: var(--font-size-body);\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	result, err := env.Grep(context.Background(), "--font-size-body", dir, "", false, 100, "content")
	if err != nil {
		t.Fatalf("Grep with dash-prefixed pattern: %v", err)
	}
	if !strings.Contains(result, "styles.css") {
		t.Fatalf("expected a literal match in styles.css, got: %q", result)
	}
}

// TestGrepNative_ContextLines: the native fallback must return the requested
// number of surrounding lines around each match.
func TestGrepNative_ContextLines(t *testing.T) {
	dir := t.TempDir()
	content := "before2\nbefore1\nMATCH line\nafter1\nafter2\n"
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	result, err := env.grepNative(context.Background(), "MATCH", dir, "", false, 100, "", 1)
	if err != nil {
		t.Fatalf("grepNative with context_lines: %v", err)
	}
	if !strings.Contains(result, "MATCH line") {
		t.Fatalf("expected the match line itself, got: %q", result)
	}
	if !strings.Contains(result, "before1") {
		t.Fatalf("expected one line of context before the match, got: %q", result)
	}
	if !strings.Contains(result, "after1") {
		t.Fatalf("expected one line of context after the match, got: %q", result)
	}
	if strings.Contains(result, "before2") || strings.Contains(result, "after2") {
		t.Fatalf("context_lines=1 should not include the second line away from the match, got: %q", result)
	}
}

// TestGrep_ContextLines_Ripgrep: the ripgrep path (when rg is available) must
// also honor context_lines, via "-C".
func TestGrep_ContextLines_Ripgrep(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep not installed; cannot exercise the rg path")
	}
	dir := t.TempDir()
	content := "before2\nbefore1\nMATCH line\nafter1\nafter2\n"
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	result, err := env.Grep(context.Background(), "MATCH", dir, "", false, 100, "content", 1)
	if err != nil {
		t.Fatalf("Grep with context_lines via rg: %v", err)
	}
	if !strings.Contains(result, "MATCH line") {
		t.Fatalf("expected the match line itself, got: %q", result)
	}
	if !strings.Contains(result, "before1") {
		t.Fatalf("expected one line of context before the match, got: %q", result)
	}
	if !strings.Contains(result, "after1") {
		t.Fatalf("expected one line of context after the match, got: %q", result)
	}
}

func TestExecCommand_ShellSelection(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	result, err := env.ExecCommand(context.Background(), "echo hello", 5000, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Stdout, "hello") {
		t.Errorf("expected stdout to contain 'hello', got: %q", result.Stdout)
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
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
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

func TestExecCommand_UsesNonLoginShell(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx := context.Background()

	// $0 in a login shell is "-bash" (with leading dash), in a non-login shell it's "/bin/bash" or "bash".
	// A login shell also sources ~/.bash_profile which can introduce side effects.
	res, err := env.ExecCommand(ctx, "echo $0", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	// Non-login shell should report /bin/bash, not -bash.
	out := strings.TrimSpace(res.Stdout)
	if strings.HasPrefix(out, "-") {
		t.Fatalf("expected non-login shell, but $0 = %q (leading dash = login shell)", out)
	}
}

func TestEnvVarPolicy_CoreOnly_IncludesLanguageToolchainPaths(t *testing.T) {
	// Set language toolchain vars and verify they pass through CoreOnly policy.
	t.Setenv("CARGO_HOME", "/home/user/.cargo")
	t.Setenv("NVM_DIR", "/home/user/.nvm")
	t.Setenv("RUSTUP_HOME", "/home/user/.rustup")
	t.Setenv("PYENV_ROOT", "/home/user/.pyenv")

	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyCoreOnly

	ctx := context.Background()
	res, err := env.ExecCommand(ctx, "env", 5000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	for _, v := range []string{"CARGO_HOME=", "NVM_DIR=", "RUSTUP_HOME=", "PYENV_ROOT="} {
		if !strings.Contains(res.Stdout, v) {
			t.Errorf("CoreOnly policy should include %s", v)
		}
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

func TestExecCommand_SIGTERM_ThenSIGKILL_Escalation(t *testing.T) {
	// Process traps SIGTERM and ignores it; should be killed via SIGKILL after 2s.
	env := NewLocalExecutionEnvironment(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	res, err := env.ExecCommand(ctx, "trap '' TERM; sleep 30", 50, "", nil)
	dur := time.Since(start)

	if err == nil {
		t.Fatalf("expected error, got nil (res=%+v)", res)
	}
	if !res.TimedOut {
		t.Fatalf("expected timed_out=true, got %+v", res)
	}
	// Should complete within ~5s: 50ms timeout + 2s SIGTERM wait + SIGKILL.
	if dur > 6*time.Second {
		t.Fatalf("expected SIGKILL escalation to complete within 6s; took %s", dur)
	}
}

func TestFilteredEnv_AllowListIncludesLanguageToolchainVars(t *testing.T) {
	for _, k := range []string{"CARGO_HOME", "NVM_DIR", "RUSTUP_HOME", "PYENV_ROOT"} {
		t.Setenv(k, "/test/"+k)
	}
	env := filteredEnv(nil)
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	for _, k := range []string{"CARGO_HOME", "NVM_DIR", "RUSTUP_HOME", "PYENV_ROOT"} {
		if _, ok := envMap[k]; !ok {
			t.Errorf("missing %s in default filtered env", k)
		}
	}
}

func TestFilteredEnv_ExcludesTOKEN_PASSWORD_CREDENTIAL(t *testing.T) {
	t.Setenv("MY_TOKEN", "secret")
	t.Setenv("DB_PASSWORD", "secret")
	t.Setenv("AWS_CREDENTIAL", "secret")
	t.Setenv("SAFE_VAR", "visible")

	env := filteredEnv(nil)
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	for _, k := range []string{"MY_TOKEN", "DB_PASSWORD", "AWS_CREDENTIAL"} {
		if _, ok := envMap[k]; ok {
			t.Errorf("%s should be excluded but was present", k)
		}
	}
	if _, ok := envMap["SAFE_VAR"]; !ok {
		t.Error("SAFE_VAR should be present but was excluded")
	}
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

func TestGrep_OutputMode_FilesWithMatches(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hello again"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.txt"), []byte("no match"), 0644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	result, err := env.Grep(context.Background(), "hello", dir, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "a.txt") || !strings.Contains(result, "b.txt") {
		t.Errorf("expected file names in result: %q", result)
	}
	// Should NOT contain matching line content.
	if strings.Contains(result, "hello world") {
		t.Error("files_with_matches should not include line content")
	}
	if strings.Contains(result, "hello again") {
		t.Error("files_with_matches should not include line content")
	}
}

func TestGrep_OutputMode_Count(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\nhello"), 0644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	result, err := env.Grep(context.Background(), "hello", dir, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	// Assert "a.txt:2" rather than just "2" to avoid false-positives from
	// any digit appearing in timestamps, paths, or a wrong count value.
	// Consistent with TestGrepNative_OutputMode_Count which checks "a.txt:2".
	if !strings.Contains(result, "a.txt:2") {
		t.Errorf("expected a.txt:2 in count output: %q", result)
	}
}

func TestGrep_OutputMode_ContentDefault(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	// Empty string should behave as "content" (default)
	result, err := env.Grep(context.Background(), "hello", dir, "", false, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "hello world") {
		t.Errorf("expected line content in default mode: %q", result)
	}

	// Explicit "content" should also work
	result2, err := env.Grep(context.Background(), "hello", dir, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result2, "hello world") {
		t.Errorf("expected line content in explicit content mode: %q", result2)
	}
}

func TestGrepNative_OutputMode_FilesWithMatches(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hello again"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.txt"), []byte("no match"), 0644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)

	result, err := env.grepNative(context.Background(), "hello", dir, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "a.txt") || !strings.Contains(result, "b.txt") {
		t.Errorf("expected file names in result: %q", result)
	}
	if strings.Contains(result, "hello world") {
		t.Error("files_with_matches should not include line content")
	}
	if strings.Contains(result, "c.txt") {
		t.Error("non-matching file should not appear")
	}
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

func TestGrepNative_OutputMode_Count(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\nhello\ngoodbye"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hello once"), 0644); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(dir)

	result, err := env.grepNative(context.Background(), "hello", dir, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	// Should contain file:count format
	if !strings.Contains(result, "a.txt:2") {
		t.Errorf("expected a.txt:2 in count output: %q", result)
	}
	if !strings.Contains(result, "b.txt:1") {
		t.Errorf("expected b.txt:1 in count output: %q", result)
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

func TestExecCommand_OversizedScriptOver128KiBSucceedsViaScratchFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX bash oversized script test")
	}
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()

	// Exceed Linux MAX_ARG_STRLEN (131072 bytes) for a single argv element.
	padding := strings.Repeat("#"+strings.Repeat("a", 98)+"\n", 1400) // ~140 KiB
	script := fmt.Sprintf("%sprintf 'oversized-ok:%d'\n", padding, len(padding))

	res, err := env.ExecCommand(context.Background(), script, 10_000, dir, nil)
	if err != nil {
		t.Fatalf("ExecCommand (>128 KiB) returned error: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "oversized-ok:") {
		t.Fatalf("ExecCommand (>128 KiB) = exit:%d stdout:%q stderr:%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}
