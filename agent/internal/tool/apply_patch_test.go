package tool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

// testMutator exercises an unrestricted off environment against real files.
func testMutator(dir string) execenv.FileMutator {
	return execenv.NewLocalExecutionEnvironment(dir)
}

// confinedPatchMutator contains untrusted patch paths inside the test fixture.
func confinedPatchMutator(t *testing.T, dir string) execenv.FileMutator {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:     sandbox.ModeRestricted,
		FileTool: sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{dir}, WriteRoots: []string{dir}},
	}
	return env
}

func TestApplyPatch_AddUpdateMoveDelete(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\nthree\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "d.txt"), []byte("delete me\n"), 0o644)

	patch := `*** Begin Patch
*** Add File: b.txt
+hello
+world
*** Update File: a.txt
@@
 one
-two
+TWO
 three
*** Update File: b.txt
*** Move to: c.txt
@@
 hello
 world
*** Delete File: d.txt
*** End Patch
`
	out, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	wantLines := []string{
		"A b.txt",
		"M a.txt",
		"R b.txt -> c.txt",
		"D d.txt",
	}
	for _, want := range wantLines {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}

	// a.txt updated
	ab, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatalf("read a.txt: %v", err)
	}
	if strings.TrimSpace(string(ab)) != "one\nTWO\nthree" {
		t.Fatalf("a.txt: %q", string(ab))
	}
	// b.txt moved to c.txt
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); err == nil {
		t.Fatalf("expected b.txt to be moved away")
	}
	b, err := os.ReadFile(filepath.Join(dir, "c.txt"))
	if err != nil {
		t.Fatalf("read c.txt: %v", err)
	}
	if strings.TrimSpace(string(b)) != "hello\nworld" {
		t.Fatalf("c.txt: %q", string(b))
	}

	// d.txt deleted
	if _, err := os.Stat(filepath.Join(dir, "d.txt")); err == nil {
		t.Fatalf("expected d.txt to be deleted")
	}
}

// TestApplyPatch_DeleteFailureNotReportedAsApplied pins issue #2376: when the
// filesystem removal genuinely fails (injected read-only boundary → EPERM),
// apply_patch must return an error, not report the deleted path as applied, and
// must leave the target on disk.
func TestApplyPatch_DeleteFailureNotReportedAsApplied(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(target, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fm := execenv.NewLocalExecutionEnvironment(dir).SetFs(afero.NewReadOnlyFs(afero.NewOsFs()))

	out, _, err := ApplyPatch(t.Context(), fm, "*** Begin Patch\n*** Delete File: keep.txt\n*** End Patch\n")
	if err == nil {
		t.Fatalf("ApplyPatch reported success after a failed remove: %q", out)
	}
	if _, statErr := os.Stat(target); statErr != nil {
		t.Errorf("a failed delete must leave the file in place: %v", statErr)
	}
}

func TestApplyPatch_SummaryPrefixesMoveToSamePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "same.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := `*** Begin Patch
*** Update File: same.txt
*** Move to: same.txt
@@
 line1
+line2
*** End Patch
`
	out, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	if !strings.Contains(out, "M same.txt") {
		t.Fatalf("expected 'M same.txt' when Move to names the same path, got:\n%s", out)
	}
	if strings.Contains(out, "->") {
		t.Fatalf("unexpected rename arrow when Move to names same path:\n%s", out)
	}
}

func TestApplyPatch_EndOfFileMarker(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.txt\n@@ line1\n line1\n-line2\n+replaced\n line3\n*** End of File\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch with End of File marker: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if !strings.Contains(string(got), "replaced") {
		t.Fatal("patch not applied")
	}
	if strings.Contains(string(got), "line2") {
		t.Fatal("replaced line 'line2' should have been removed by patch")
	}
}

func TestApplyPatch_FuzzyWhitespaceMatching(t *testing.T) {
	dir := t.TempDir()
	// File has trailing spaces and tabs mixed in
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("  hello world  \n  goodbye\t\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.txt\n@@ hello\n hello world\n-goodbye\n+farewell\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch with whitespace mismatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if !strings.Contains(string(got), "farewell") {
		t.Fatal("fuzzy match patch not applied")
	}
	if strings.Contains(string(got), "goodbye") {
		t.Fatal("replaced line 'goodbye' should have been removed by patch")
	}
}

func TestApplyPatch_ContextHintDisambiguates(t *testing.T) {
	dir := t.TempDir()
	content := "func foo():\n    return 1\n\nfunc bar():\n    return 1\n"
	if err := os.WriteFile(filepath.Join(dir, "f.py"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// Both functions have "    return 1" — the @@ hint disambiguates
	patch := "*** Begin Patch\n*** Update File: f.py\n@@ func bar():\n-    return 1\n+    return 2\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.py"))
	lines := strings.Split(string(got), "\n")
	// foo should still return 1, bar should return 2
	if !strings.Contains(lines[1], "return 1") {
		t.Fatal("foo's return was modified")
	}
	if !strings.Contains(lines[4], "return 2") {
		t.Fatal("bar's return was not modified")
	}
}

func TestApplyPatch_SearchesWholeOldBlock(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"func first() {",
		"\tmodel := \"openai/gpt-5\"",
		"\treturn model",
		"}",
		"",
		"func second() {",
		"\tmodel := \"openai/gpt-5\"",
		"\tconfig := loadConfig()",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \tmodel := \"openai/gpt-5\"\n \tconfig := loadConfig()\n+\tfastCheapModel := \"openai/gpt-5-mini\"\n }\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.go"))
	text := string(got)
	if strings.Contains(text, "func first() {\n\tmodel := \"openai/gpt-5\"\n\tfastCheapModel") {
		t.Fatalf("patch applied to first matching anchor instead of whole block:\n%s", text)
	}
	if !strings.Contains(text, "func second() {\n\tmodel := \"openai/gpt-5\"\n\tconfig := loadConfig()\n\tfastCheapModel := \"openai/gpt-5-mini\"\n}") {
		t.Fatalf("patch did not apply to whole-block match:\n%s", text)
	}
}

func TestApplyPatch_HintCanBeFirstOldLine(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"func target() {",
		"\treturn oldValue",
		"}",
		"",
		"func unrelated() {",
		"\treturn oldValue",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@ func unrelated() {\n func unrelated() {\n-\treturn oldValue\n+\treturn newValue\n }\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.go"))
	text := string(got)
	if strings.Contains(text, "func target() {\n\treturn newValue\n}") {
		t.Fatalf("patch applied to earlier block instead of hinted block:\n%s", text)
	}
	if !strings.Contains(text, "func unrelated() {\n\treturn newValue\n}") {
		t.Fatalf("patch did not update hinted block:\n%s", text)
	}
}

func TestApplyPatch_SequenceSearchMatchesOpenAILeniency(t *testing.T) {
	dir := t.TempDir()
	content := "func f() {\n\toldCall()   \n\treturn\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \toldCall()\n \treturn\n+\t// done\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.go"))
	if !strings.Contains(string(got), "\toldCall()   \n\treturn\n\t// done\n") {
		t.Fatalf("patch did not apply with trailing-whitespace leniency:\n%s", string(got))
	}
}

func TestApplyPatch_FuzzyMatchPreservesOriginalContextLines(t *testing.T) {
	dir := t.TempDir()
	content := "func f() {\n\toldCall()   \n\treturn\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \toldCall()\n-\treturn\n+\treturn nil\n }\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.go"))
	if !strings.Contains(string(got), "\toldCall()   \n\treturn nil\n") {
		t.Fatalf("fuzzy context line was not preserved from original file:\n%s", string(got))
	}
	if strings.Contains(string(got), "\toldCall()\n\treturn nil\n") {
		t.Fatalf("fuzzy context line was rewritten from patch text:\n%s", string(got))
	}
}

func TestApplyPatch_SequenceSearchMatchesInternalWhitespaceFuzzily(t *testing.T) {
	dir := t.TempDir()
	content := "func f() {\n\tconst value    = 1\n\treturn value\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \tconst value = 1\n-\treturn value\n+\treturn value + 1\n }\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.go"))
	if !strings.Contains(string(got), "\tconst value    = 1\n\treturn value + 1\n") {
		t.Fatalf("patch did not apply while preserving internally fuzzy context:\n%s", string(got))
	}
}

func TestApplyPatch_MultiHunkSingleFile(t *testing.T) {
	dir := t.TempDir()
	content := "alpha\nbeta\ngamma\ndelta\nepsilon\n"
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.txt\n@@ alpha\n alpha\n-beta\n+BETA\n@@ delta\n delta\n-epsilon\n+EPSILON\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch multi-hunk: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	s := string(got)
	if !strings.Contains(s, "BETA") {
		t.Fatal("first hunk not applied")
	}
	if !strings.Contains(s, "EPSILON") {
		t.Fatal("second hunk not applied")
	}
	if !strings.Contains(s, "gamma") {
		t.Fatal("unchanged line gamma should be preserved")
	}
}

func TestApplyPatch_FuzzyMatch_UnicodeQuotes(t *testing.T) {
	// File uses straight quotes, patch uses curly quotes.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test.go"), []byte("fmt.Println(\"hello world\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a v4a-style patch that uses curly quotes in the delete line.
	patch := "*** Begin Patch\n*** Update File: test.go\n@@\n-fmt.Println(\u201Chello world\u201D)\n+fmt.Println(\"goodbye world\")\n*** End Patch\n"

	result, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("expected patch to apply with Unicode fuzzy matching: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "test.go"))
	if !strings.Contains(string(got), "goodbye world") {
		t.Errorf("expected result to contain 'goodbye world', got:\n%s\nresult: %s", string(got), result)
	}
	if strings.Contains(string(got), "hello world") {
		t.Errorf("original line 'hello world' should have been removed by patch, got:\n%s", string(got))
	}
}

func TestApplyPatch_ContextMismatchReportsContextAndCandidates(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"func first() {",
		"\tmodel := \"openai/gpt-5\"",
		"\treturn model",
		"}",
		"",
		"func second() {",
		"\tgot, err := resolve()",
		"\tif err != nil {",
		"\t\treturn err",
		"\t}",
		"\tmodel := \"openai/gpt-5\"",
		"\treturn model",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \tgot, err := resolve()\n \tmodel := \"openai/gpt-5\"\n+\tfastCheapModel := \"openai/gpt-5-mini\"\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err == nil {
		t.Fatal("expected patch mismatch")
	}
	assertPatchMismatch(t, err, 1, "\tmodel := \"openai/gpt-5\"", "\tif err != nil {", 8)
}

func TestApplyPatch_ContextMismatchEndsWithRecoveryPointer(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"func first() {",
		"\tmodel := \"openai/gpt-5\"",
		"\treturn model",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \tmodel := \"openai/gpt-5\"\n-\treturn nonexistent\n+\treturn model\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	mm, ok := errors.AsType[*PatchMismatchError](err)
	if !ok {
		t.Fatalf("err = %v, want *PatchMismatchError", err)
	}
	if mm.FileState != PatchFileStateUnknown {
		t.Fatalf("default FileState = %v, want PatchFileStateUnknown", mm.FileState)
	}

	cases := []struct {
		name         string
		state        PatchFileState
		wantSuffix   string
		forbidSubstr string
	}{
		{
			name:         "unknown",
			state:        PatchFileStateUnknown,
			wantSuffix:   "re-read the target region with read_file, then rebuild the patch",
			forbidSubstr: "the file has changed",
		},
		{
			name:         "unchanged",
			state:        PatchFileStateUnchanged,
			wantSuffix:   "the file has not changed since your last read or write; inspect the mismatch and snippet above, then rebuild the patch",
			forbidSubstr: "the file has changed",
		},
		{
			name:         "changed",
			state:        PatchFileStateChanged,
			wantSuffix:   "the file has changed since your last read or write; re-read the target region with read_file, then rebuild the patch",
			forbidSubstr: "has not changed",
		},
	}
	for _, tc := range cases {
		mm.FileState = tc.state
		msg := mm.Error()
		if !strings.HasSuffix(msg, tc.wantSuffix) {
			t.Fatalf("%s: error does not end with expected recovery pointer:\n%s", tc.name, msg)
		}
		if strings.Contains(msg, tc.forbidSubstr) {
			t.Fatalf("%s: error unexpectedly contains %q:\n%s", tc.name, tc.forbidSubstr, msg)
		}
	}
}

func TestApplyPatch_DeleteMismatchReportsFullBlockCandidate(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"func before() {",
		"\tclose(done)",
		"}",
		"",
		"func target() {",
		"\tdefer sess.Close()",
		"\tclose(done)",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "hook_test.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: hook_test.go\n@@\n func target() {\n-\tclose(done)\n+\tclose(complete)\n }\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err == nil {
		t.Fatal("expected patch mismatch")
	}
	assertPatchMismatch(t, err, 1, "\tclose(done)", "\tdefer sess.Close()", 6)
}

func TestApplyPatch_ConfinedRejectsPathTraversalAndAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	cases := []string{
		`*** Begin Patch
*** Add File: ../x.txt
+nope
*** End Patch
`,
		`*** Begin Patch
*** Add File: /abs.txt
+nope
*** End Patch
`,
	}
	for _, p := range cases {
		if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), p); err == nil {
			t.Fatalf("expected error for patch:\n%s", p)
		}
	}
}

func TestApplyPatch_AbsolutePathUnderRootDir(t *testing.T) {
	dir := t.TempDir()
	// Write a file at dir/hello.txt
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello\n"), 0644)

	// Patch using an absolute path that is under rootDir — should succeed.
	patch := fmt.Sprintf(`*** Begin Patch
*** Update File: %s/hello.txt
@@
-hello
+world
*** End Patch
`, dir)
	touched, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("absolute path under rootDir should succeed: %v", err)
	}
	if !strings.Contains(touched, "hello.txt") {
		t.Fatalf("unexpected touched files: %v", touched)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(got) != "world\n" {
		t.Fatalf("file content: %q", string(got))
	}
}

func TestApplyPatch_ConfinedAbsolutePathOutsideRootDir(t *testing.T) {
	dir := t.TempDir()
	// An absolute path that is NOT under rootDir — should still be rejected.
	patch := `*** Begin Patch
*** Add File: /etc/shadow
+nope
*** End Patch
`
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
		t.Fatal("absolute path outside rootDir should be rejected")
	}
}

func TestApplyPatch_SandboxOffOutsideWorkingDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(base, "source.txt")
	target := filepath.Join(base, "target.txt")
	fm := testMutator(root)
	patches := []string{
		"*** Begin Patch\n*** Add File: ../source.txt\n+original\n*** End Patch\n",
		fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n*** Move to: %s\n@@\n-original\n+updated\n*** End Patch\n", source, target),
	}
	for _, patch := range patches {
		if _, _, err := ApplyPatch(t.Context(), fm, patch); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "updated\n" {
		t.Fatalf("patched file = %q, %v", got, err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("moved source = %v", err)
	}
	if _, _, err := ApplyPatch(t.Context(), fm, fmt.Sprintf("*** Begin Patch\n*** Delete File: %s\n*** End Patch\n", target)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("deleted target = %v", err)
	}
}

func TestApplyPatchKeepsBareBlankContextLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("first\n\nsecond\nthird\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The blank context line is written with no leading space.
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n first\n\n-second\n+SECOND\n third\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "first\n\nSECOND\nthird\n"; string(got) != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

func TestApplyPatchTrailingEmptyLineIsNotContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("one\ntwo\n\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Blank lines after the last hunk line are separators, not context: if
	// they counted, the hunk would demand a blank line after "two" that the
	// patch never described and the replacement would grow an extra one.
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n one\n-two\n+TWO\n\n\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "one\nTWO\n\nthree\n"; string(got) != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

func TestApplyPatchMismatchReportsFirstDifferingLine(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("alpha\nbeta\ngamma\ndelta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n alpha\n beta\n-GAMMA\n+gamma2\n delta\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	var mm *PatchMismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("err = %v, want *PatchMismatchError", err)
	}
	if mm.HunkLine != 2 {
		t.Errorf("HunkLine = %d, want 2", mm.HunkLine)
	}
	if mm.Want != "GAMMA" || mm.Got != "gamma" {
		t.Errorf("Want/Got = %q/%q, want GAMMA/gamma", mm.Want, mm.Got)
	}
	if mm.Line != 3 {
		t.Errorf("Line = %d, want 3", mm.Line)
	}
}

func TestPatchMissWithChangedFirstLine(t *testing.T) {
	t.Parallel()

	t.Run("unique candidate and rebuild advice", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "unrelated start\nanother line\nowner: new\nship Friday\ntail line\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: config.txt\n@@\n-owner: old\n-ship Friday\n+owner: old\n+ship Saturday\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 3 || mm.Want != "owner: old" || mm.Got != "owner: new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Want:%q Got:%q}, want {0 3 %q %q}",
				mm.HunkLine, mm.Line, mm.Want, mm.Got, "owner: old", "owner: new")
		}
		if mm.FileState != PatchFileStateUnknown {
			t.Fatalf("default FileState = %v, want PatchFileStateUnknown", mm.FileState)
		}
		msg := mm.Error()
		if !strings.Contains(msg, "nearest candidate") {
			t.Fatalf("error missing nearest-candidate label:\n%s", msg)
		}
		if !strings.Contains(msg, "if the nearest candidate is the target, rebuild the patch from the snippet above") {
			t.Fatalf("error missing rebuild advice:\n%s", msg)
		}
		if strings.Contains(msg, "the file has changed") || strings.Contains(msg, "the file has not changed") {
			t.Fatalf("unknown state should carry no state warning:\n%s", msg)
		}
		for _, tc := range []struct {
			state PatchFileState
			warn  string
		}{
			{PatchFileStateUnchanged, "the file has not changed since your last read or write"},
			{PatchFileStateChanged, "the file has changed since your last read or write"},
		} {
			mm.FileState = tc.state
			msg := mm.Error()
			if !strings.Contains(msg, tc.warn) || !strings.Contains(msg, "rebuild the patch from the snippet above") {
				t.Fatalf("state %v error missing warning/rebuild advice:\n%s", tc.state, msg)
			}
		}
		mm.FileState = PatchFileStateUnknown
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
		retry := "*** Begin Patch\n*** Update File: config.txt\n@@\n-owner: new\n-ship Friday\n+owner: new\n+ship Saturday\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), retry); err != nil {
			t.Fatalf("corrected retry: %v", err)
		}
		got, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want := "unrelated start\nanother line\nowner: new\nship Saturday\ntail line\n"; string(got) != want {
			t.Fatalf("retry file = %q, want %q", got, want)
		}
	})

	t.Run("candidate after hint", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "owner: new\nship Friday\n// scope marker\nother line\nowner: new\nship Friday\ntail line\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: config.txt\n@@ // scope marker\n-owner: old\n-ship Friday\n+owner: old\n+ship Saturday\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 5 || mm.Got != "owner: new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Got:%q}, want {0 5 %q}", mm.HunkLine, mm.Line, mm.Got, "owner: new")
		}
		msg := mm.Error()
		if !strings.Contains(msg, "nearest candidate") || !strings.Contains(msg, "rebuild the patch from the snippet above") {
			t.Fatalf("hinted error missing candidate or rebuild advice:\n%s", msg)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
		retry := "*** Begin Patch\n*** Update File: config.txt\n@@ // scope marker\n-owner: new\n-ship Friday\n+owner: new\n+ship Saturday\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), retry); err != nil {
			t.Fatalf("corrected retry: %v", err)
		}
	})

	t.Run("tied candidate keeps conservative advice", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "owner: new\nship Friday\nseparator\nowner: new\nship Friday\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: config.txt\n@@\n-owner: old\n-ship Friday\n+owner: old\n+ship Saturday\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 1 || mm.Got != "owner: new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Got:%q}, want {0 1 %q}", mm.HunkLine, mm.Line, mm.Got, "owner: new")
		}
		msg := mm.Error()
		if !strings.Contains(msg, "one of several candidates") {
			t.Fatalf("tied error missing one-of-several label:\n%s", msg)
		}
		if !strings.HasSuffix(msg, "re-read the target region with read_file, then rebuild the patch") {
			t.Fatalf("tied error lost conservative recovery pointer:\n%s", msg)
		}
		if strings.Contains(msg, "rebuild the patch from the snippet") {
			t.Fatalf("tied error must not suggest rebuilding from one candidate:\n%s", msg)
		}
	})

	t.Run("old span beyond three lines keeps conservative advice", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "unrelated start\nowner: new\nship Friday\nthird line\nfourth line\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: config.txt\n@@\n-owner: old\n-ship Friday\n-third line\n-fourth line\n+owner: new\n+ship Friday\n+third line\n+fourth line\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 2 || mm.Got != "owner: new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Got:%q}, want {0 2 %q}", mm.HunkLine, mm.Line, mm.Got, "owner: new")
		}
		msg := mm.Error()
		if !strings.Contains(msg, "nearest candidate") {
			t.Fatalf("long-span error missing nearest-candidate label:\n%s", msg)
		}
		if !strings.HasSuffix(msg, "re-read the target region with read_file, then rebuild the patch") {
			t.Fatalf("long-span error lost conservative recovery pointer:\n%s", msg)
		}
		if strings.Contains(msg, "rebuild the patch from the snippet") {
			t.Fatalf("long-span error must not suggest rebuilding from a partial span:\n%s", msg)
		}
	})
}

func TestFormatLineSnippetBoundedStopsWhenOmissionMarkerCannotFit(t *testing.T) {
	t.Parallel()
	target := strings.Repeat("x", 60)
	lines := []string{"before", target, strings.Repeat("y", 300), "after"}
	snippet, _, omitted := formatLineSnippetBounded(lines, 2, 2, 100)
	if !strings.Contains(snippet, target) {
		t.Fatalf("snippet dropped the target line: %q", snippet)
	}
	if !slices.Contains(omitted, 3) {
		t.Fatalf("omitted = %v, want oversized line 3 reported", omitted)
	}
	if strings.Contains(snippet, "after") {
		t.Fatalf("snippet skipped line 3 and continued to line 4: %q", snippet)
	}
}

func TestPatchMissOmittedCandidateWithUnchangedFileRequestsReread(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.txt")
	assetLine := "asset = \"" + strings.Repeat("x", 2390) + "\""
	orig := assetLine + "\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	oldLine := assetLine[:1200]
	patch := "*** Begin Patch\n*** Update File: config.txt\n@@\n-" + oldLine + "\n+asset = \"updated\"\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	mm, ok := errors.AsType[*PatchMismatchError](err)
	if !ok {
		t.Fatalf("err = %v, want *PatchMismatchError", err)
	}
	mm.FileState = PatchFileStateUnchanged
	msg := mm.Error()
	const status = "the file has not changed since your last read or write; "
	const reread = "re-read the target region with read_file, then rebuild the patch"
	if !strings.HasSuffix(msg, status+reread) {
		t.Fatalf("unchanged omitted-candidate error does not request a targeted reread:\n%s", msg)
	}
	if strings.Contains(msg, "inspect the mismatch and snippet above") ||
		strings.Contains(msg, "rebuild the patch from the snippet above") {
		t.Fatalf("unchanged omitted-candidate error still relies on incomplete snippet:\n%s", msg)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != orig {
		t.Fatalf("file changed on miss: got %q, want %q", string(got), orig)
	}
}

func TestPatchMissBoundsCandidateContext(t *testing.T) {
	t.Parallel()
	longLine := "const asset = \"" + strings.Repeat("x", 12000) + "\""
	const patch = "*** Begin Patch\n*** Update File: config.txt\n@@\n-setting = old\n+setting = updated\n*** End Patch\n"

	t.Run("long following line keeps candidate and rebuild advice in the tail", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "setting = new\n" + longLine + "\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 1 || mm.Got != "setting = new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Got:%q}, want {0 1 %q}", mm.HunkLine, mm.Line, mm.Got, "setting = new")
		}
		msg := mm.Error()
		if len(msg) >= 10_000 {
			t.Fatalf("error length = %d, want bounded context under the 10,000-char output tail (got %.200q...)", len(msg), msg)
		}
		if strings.Contains(msg, strings.Repeat("x", 100)) {
			t.Fatalf("error included the oversized neighboring line:\n%s", msg)
		}
		for _, want := range []string{
			"expected lines not found in config.txt at line 1",
			"nearest candidate at line 1",
			"setting = new",
			"rebuild the patch from the snippet above",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error missing %q:\n%s", want, msg)
			}
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
	})

	t.Run("target below a long preceding line is shown", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "before = true\n" + longLine + "\nsetting = new\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 3 || mm.Got != "setting = new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Got:%q}, want {0 3 %q}", mm.HunkLine, mm.Line, mm.Got, "setting = new")
		}
		msg := mm.Error()
		if len(msg) >= 10_000 {
			t.Fatalf("error length = %d, want bounded context under the 10,000-char output tail (got %.200q...)", len(msg), msg)
		}
		if strings.Contains(msg, strings.Repeat("x", 100)) {
			t.Fatalf("error included the oversized neighboring line:\n%s", msg)
		}
		if !strings.Contains(msg, "nearest candidate at line 3") {
			t.Fatalf("error lost candidate location:\n%s", msg)
		}
		if !strings.Contains(msg, "> 3 | setting = new") {
			t.Fatalf("error omitted the short target below the long line:\n%s", msg)
		}
		if !strings.Contains(msg, "rebuild the patch from the snippet above") {
			t.Fatalf("error lost rebuild advice for a fully shown candidate:\n%s", msg)
		}
	})

	t.Run("primary candidate stays next to recovery after large expected echo", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := "owner = new\n" + longLine + "\ntail = true\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		hugePatch := "*** Begin Patch\n*** Update File: config.txt\n@@\n-owner = old\n " + longLine + "\n+owner = new\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), hugePatch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 1 || mm.Got != "owner = new" {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d Got:%q}, want {0 1 %q}", mm.HunkLine, mm.Line, mm.Got, "owner = new")
		}
		msg := mm.Error()
		if len(msg) < 10_000 {
			t.Fatalf("error length = %d, want the huge expected-line echo to exercise tail truncation", len(msg))
		}
		tail := msg[max(0, len(msg)-10_000):]
		for _, want := range []string{
			"File context around nearest candidate at line 1",
			"> 1 | owner = new",
			"re-read the target region with read_file, then rebuild the patch",
		} {
			if !strings.Contains(tail, want) {
				t.Fatalf("output tail missing %q:\n%s", want, tail)
			}
		}
		if strings.Contains(tail, "rebuild the patch from the snippet") {
			t.Fatalf("tail suggested rebuilding from an incomplete target block:\n%s", tail)
		}
		if echo := strings.Index(msg, "Expected old/context lines from patch:"); echo < 0 || strings.Index(msg, "File context around nearest candidate") < echo {
			t.Fatalf("primary candidate block was not placed after expected-line echo:\n%s", msg)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
	})

	t.Run("partial-match diagnostic keeps context below a long line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := longLine + "\nalpha\nbeta\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		partialPatch := "*** Begin Patch\n*** Update File: config.txt\n@@\n alpha\n-gamma\n+delta\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), partialPatch)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 1 || mm.Line != 3 {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d}, want {1 3}", mm.HunkLine, mm.Line)
		}
		msg := mm.Error()
		if len(msg) >= 10_000 || strings.Contains(msg, strings.Repeat("x", 100)) {
			t.Fatalf("error included the oversized preceding line (%d bytes):\n%.200q...", len(msg), msg)
		}
		for _, want := range []string{"File context around line 3:", " 2 | alpha", "> 3 | beta"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("partial-match diagnostic missing %q:\n%s", want, msg)
			}
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
	})

	t.Run("oversized row is omitted while nearby target row survives", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		orig := longLine + "\nsetting = new\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		hunk := "*** Begin Patch\n*** Update File: config.txt\n@@\n-const asset = \"stale\"\n setting = new\n+const asset = \"new\"\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), hunk)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 1 {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d}, want {0 1}", mm.HunkLine, mm.Line)
		}
		msg := mm.Error()
		const label = "File context around nearest candidate at line 1:\n"
		at := strings.Index(msg, label)
		if at < 0 {
			t.Fatalf("error missing candidate context label:\n%s", msg)
		}
		const recovery = "re-read the target region with read_file, then rebuild the patch"
		end := strings.Index(msg[at:], recovery)
		if end < 0 {
			t.Fatalf("error missing reread guidance after omitted hunk row:\n%s", msg)
		}
		section := msg[at : at+end]
		if !strings.Contains(section, "omitted") {
			t.Fatalf("candidate context did not mark the oversized row omitted:\n%s", section)
		}
		if !strings.Contains(section, "setting = new") {
			t.Fatalf("candidate context dropped the short row that anchored the match:\n%s", section)
		}
		if strings.Contains(section, strings.Repeat("x", 100)) {
			t.Fatalf("candidate context included the oversized row:\n%s", section)
		}
		if strings.Contains(msg, "rebuild the patch from the snippet") {
			t.Fatalf("error suggested rebuilding from a partially omitted hunk:\n%s", msg)
		}
		tail := msg[max(0, len(msg)-10_000):]
		if !strings.Contains(tail, "omitted") || !strings.Contains(tail, "setting = new") || !strings.Contains(tail, recovery) {
			t.Fatalf("output tail lost omitted-row context or recovery advice:\n%s", tail)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
	})

	t.Run("nearest candidate got value respects snippet budget", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.txt")
		asset := "asset = \"" + strings.Repeat("x", 12000) + "\""
		orig := "name = demo\nsetting = keep\n" + asset + "\nafter = keep\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		hunk := "*** Begin Patch\n*** Update File: config.txt\n@@\n-asset = \"placeholder\"\n+asset = \"replaced\"\n after = keep\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), hunk)
		mm, ok := errors.AsType[*PatchMismatchError](err)
		if !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		if mm.HunkLine != 0 || mm.Line != 3 || mm.Got != asset {
			t.Fatalf("mismatch = {HunkLine:%d Line:%d GotLen:%d}, want {0 3 %d}", mm.HunkLine, mm.Line, len(mm.Got), len(asset))
		}
		msg := mm.Error()
		if len(msg) >= 10_000 || strings.Contains(msg, strings.Repeat("x", 100)) {
			t.Fatalf("error was not bounded for the oversized nearest-candidate got value (%d bytes):\n%.200q...", len(msg), msg)
		}
		const recovery = "re-read the target region with read_file, then rebuild the patch"
		tail := msg[max(0, len(msg)-10_000):]
		for _, want := range []string{
			"expected lines not found in config.txt at line 3",
			"File context around nearest candidate at line 3:",
			"omitted",
			"after = keep",
			recovery,
		} {
			if !strings.Contains(tail, want) {
				t.Fatalf("displayed error/tail missing %q:\n%s", want, msg)
			}
		}
		if strings.Contains(msg, "rebuild the patch from the snippet") {
			t.Fatalf("error suggested rebuilding from a partially omitted hunk:\n%s", msg)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file changed on miss: got %q, want %q", got, orig)
		}
	})
}

func assertPatchMismatch(t *testing.T, err error, hunkLine int, want, got string, line int) {
	t.Helper()
	var mm *PatchMismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("err = %v, want *PatchMismatchError", err)
	}
	if mm.HunkLine != hunkLine || mm.Want != want || mm.Got != got || mm.Line != line {
		t.Fatalf("mismatch = {HunkLine:%d Want:%q Got:%q Line:%d}, want {%d %q %q %d}",
			mm.HunkLine, mm.Want, mm.Got, mm.Line, hunkLine, want, got, line)
	}
}

func TestApplyPatchBlankLineAfterHunkMarkerIsContext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("x\n\nfunc f() {\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n\n func f() {\n+\tbody()\n }\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(path)
	if want := "x\n\nfunc f() {\n\tbody()\n}\n"; string(got) != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

// A hunk whose only old line is a bare blank anchors on the first blank line
// at or after the current position, exactly as a " " context line does.
func TestApplyPatchBlankOnlyHunkAnchorsOnBlankLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("a\n\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n\n+new\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	got, _ := os.ReadFile(path)
	if want := "a\n\nnew\nb\n"; string(got) != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
}

func TestApplyPatchMismatchAtEndOfFileReportsEOF(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n*** Update File: a.go\n@@\n alpha\n beta\n-gamma\n+delta\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	var mm *PatchMismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("err = %v, want *PatchMismatchError", err)
	}
	if mm.HunkLine != 2 || mm.Want != "gamma" || !mm.GotEOF {
		t.Errorf("mismatch = {HunkLine:%d Want:%q GotEOF:%v}, want {2 gamma true}", mm.HunkLine, mm.Want, mm.GotEOF)
	}
}

func TestApplyPatch_BlankLineTolerantUniqueFallback(t *testing.T) {
	t.Parallel()

	t.Run("missing blank line preserves file blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "rank.js")
		orig := "function a() {\n  return 1\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: rank.js\n@@\n }\n-function boundaryRank(x) {\n+function boundaryRankNew(x) {\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "function a() {\n  return 1\n}\n\nfunction boundaryRankNew(x) {\n  return x\n}\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("extra blank line in context does not invent stray blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "rank.js")
		orig := "function a() {\n  return 1\n}\nfunction boundaryRank(x) {\n  return x\n}\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: rank.js\n@@\n }\n \n-function boundaryRank(x) {\n+function boundaryRankNew(x) {\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "function a() {\n  return 1\n}\nfunction boundaryRankNew(x) {\n  return x\n}\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("insertion after context with missing blank line preserves all lines", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "ins.txt")
		orig := "a\n\nb\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: ins.txt\n@@\n a\n+mid\n b\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "a\n\nmid\nb\n" && string(got) != "a\nmid\n\nb\n" {
			t.Fatalf("got:\n%q", string(got))
		}
	})

	t.Run("missing blank line with tabs vs spaces preserves file indentation and blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "tabs.go")
		orig := "func a() {\n\t}\n\n\tfmt.Println(1)\n}\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: tabs.go\n@@\n   }\n-  fmt.Println(1)\n+\tfmt.Println(2)\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "func a() {\n\t}\n\n\tfmt.Println(2)\n}\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("multi-line deletion spanning internal blank line drops internal blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "del.txt")
		orig := "top\nold1\n\nold2\nbot\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: del.txt\n@@\n top\n-old1\n-old2\n bot\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "top\nbot\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("replacement pairs separated by file blank line preserve blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "rep.txt")
		orig := "old1\n\nold2\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: rep.txt\n@@\n-old1\n+new1\n-old2\n+new2\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "new1\n\nnew2\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("replacement before context preserves trailing blank line after replacement", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "after.txt")
		orig := "old1\n\nkeep\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: after.txt\n@@\n-old1\n+new1\n keep\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "new1\n\nkeep\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("ambiguous duplicate fails with PatchMismatchError and leaves file untouched", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "dup.js")
		orig := "}\n\nfunction f() {\n  return 1\n}\n\nfunction f() {\n  return 2\n}\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: dup.js\n@@\n }\n-function f() {\n+function g() {\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		if _, ok := errors.AsType[*PatchMismatchError](err); !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file mutated on ambiguous fallback:\n%q", string(got))
		}
	})

	t.Run("hint disambiguates unique tail match and refuses ambiguous tail without falling back", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "hint.js")
		orig := "// first\n}\n\nfunction f() {\n  return 1\n}\n\n// second\n}\n\nfunction f() {\n  return 2\n}\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: hint.js\n@@ // second\n }\n-function f() {\n+function g() {\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("hint-disambiguated ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "// first\n}\n\nfunction f() {\n  return 1\n}\n\n// second\n}\n\nfunction g() {\n  return 2\n}\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}

		ambigPath := filepath.Join(dir, "hint_ambig.js")
		ambigOrig := "// start\n}\n\nfunction f() {\n  return 1\n}\n\nfunction f() {\n  return 2\n}\n"
		if err := os.WriteFile(ambigPath, []byte(ambigOrig), 0o644); err != nil {
			t.Fatal(err)
		}
		ambigPatch := "*** Begin Patch\n*** Update File: hint_ambig.js\n@@ // start\n }\n-function f() {\n+function g() {\n*** End Patch\n"
		_, _, err = ApplyPatch(t.Context(), testMutator(dir), ambigPatch)
		if _, ok := errors.AsType[*PatchMismatchError](err); !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		got, err = os.ReadFile(ambigPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != ambigOrig {
			t.Fatalf("file mutated on ambiguous hinted fallback:\n%q", string(got))
		}
	})

	t.Run("explicit deleted blank line disables fallback", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "delblank.txt")
		orig := "alpha\nbeta\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: delblank.txt\n@@\n alpha\n-\n beta\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		if _, ok := errors.AsType[*PatchMismatchError](err); !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file mutated:\n%q", string(got))
		}
	})

	t.Run("single non-blank line or boundary blank context disables fallback", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "single.txt")
		orig := "top\nalpha\n\nbeta\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		cases := []string{
			// Leading blank context line + single non-blank line.
			"*** Begin Patch\n*** Update File: single.txt\n@@\n \n-top\n+TOP\n*** End Patch\n",
			// Leading blank context line with 2 non-blank lines.
			"*** Begin Patch\n*** Update File: single.txt\n@@\n \n alpha\n-beta\n+BETA\n*** End Patch\n",
			// Trailing blank context line with 2 non-blank lines.
			"*** Begin Patch\n*** Update File: single.txt\n@@\n alpha\n-beta\n+BETA\n \n*** End Patch\n",
		}
		for _, patch := range cases {
			_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
			if _, ok := errors.AsType[*PatchMismatchError](err); !ok {
				t.Fatalf("patch %q: err = %v, want *PatchMismatchError", patch, err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != orig {
				t.Fatalf("file mutated for patch %q:\n%q", patch, string(got))
			}
		}
	})

	t.Run("ambiguous at tightest fuzzy tier refuses without loosening", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "tiers.txt")
		orig := "  alpha\n\n  beta\n\n\talpha\n\n\tbeta\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: tiers.txt\n@@\n alpha\n-beta\n+BETA\n*** End Patch\n"
		_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
		if _, ok := errors.AsType[*PatchMismatchError](err); !ok {
			t.Fatalf("err = %v, want *PatchMismatchError", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("file mutated:\n%q", string(got))
		}
	})

	t.Run("hint past unique match falls back to pos and multi-hunk continues after matched end", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "multi.js")
		orig := "}\n\nfunction first() {\n  return 1\n}\n// later anchor\nfunction second() {\n  return 2\n}\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: multi.js\n@@ // later anchor\n }\n-function first() {\n+function firstRenamed() {\n@@\n function second() {\n-  return 2\n+  return 3\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "}\n\nfunction firstRenamed() {\n  return 1\n}\n// later anchor\nfunction second() {\n  return 3\n}\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("explicit blank context between deletions preserves file blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "para.txt")
		orig := "p1a\np1b\n\np2a\np2b\n\nend\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		// Omitted blank line before "end" activates blank-line fallback; the
		// explicit blank context between -p1b and -p2a must keep the file gap.
		patch := "*** Begin Patch\n*** Update File: para.txt\n@@\n p1a\n-p1b\n \n-p2a\n p2b\n end\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "p1a\n\np2b\n\nend\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}

		// Multiple blank context lines in the patch must not duplicate a single file blank line.
		dupPath := filepath.Join(dir, "para_dup.txt")
		if err := os.WriteFile(dupPath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		dupPatch := "*** Begin Patch\n*** Update File: para_dup.txt\n@@\n p1a\n-p1b\n \n \n-p2a\n p2b\n end\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), dupPatch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err = os.ReadFile(dupPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("extra blank context between deletions does not invent blank line", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "nobrk.txt")
		orig := "p1a\np1b\np2a\np2b\n\nend\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		patch := "*** Begin Patch\n*** Update File: nobrk.txt\n@@\n p1a\n-p1b\n \n-p2a\n p2b\n end\n*** End Patch\n"
		if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
			t.Fatalf("ApplyPatch failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "p1a\np2b\n\nend\n"
		if string(got) != want {
			t.Fatalf("got:\n%q\nwant:\n%q", string(got), want)
		}
	})

	t.Run("additions around explicit blank context between deletions keep patch order", func(t *testing.T) {
		t.Parallel()
		orig := "top\ndrop1\n\ndrop2\n\nbot\n"
		cases := []struct {
			name  string
			patch string
			want  string
		}{
			{
				name:  "blank context before addition",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n top\n-drop1\n \n+added\n-drop2\n bot\n*** End Patch\n",
				want:  "top\n\nadded\n\nbot\n",
			},
			{
				name:  "addition before blank context",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n top\n-drop1\n+added\n \n-drop2\n bot\n*** End Patch\n",
				want:  "top\nadded\n\n\nbot\n",
			},
			{
				name:  "additions on both sides of blank context",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n top\n-drop1\n+added1\n \n+added2\n-drop2\n bot\n*** End Patch\n",
				want:  "top\nadded1\n\nadded2\n\nbot\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				path := filepath.Join(dir, "f.txt")
				if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, _, err := ApplyPatch(t.Context(), testMutator(dir), tc.patch); err != nil {
					t.Fatalf("ApplyPatch failed: %v", err)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tc.want {
					t.Fatalf("got:\n%q\nwant:\n%q", string(got), tc.want)
				}
			})
		}
	})

	t.Run("additions around explicit blank context between context lines keep patch order", func(t *testing.T) {
		t.Parallel()
		orig := "p1\n\np2\n\np3\n"
		cases := []struct {
			name  string
			patch string
			want  string
		}{
			{
				name:  "addition before blank context",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n p1\n+p1_more\n \n p2\n p3\n*** End Patch\n",
				want:  "p1\np1_more\n\np2\n\np3\n",
			},
			{
				name:  "addition after blank context",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n p1\n \n+p2_pre\n p2\n p3\n*** End Patch\n",
				want:  "p1\n\np2_pre\np2\n\np3\n",
			},
			{
				name:  "additions on both sides of blank context",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n p1\n+p1_more\n \n+p2_pre\n p2\n p3\n*** End Patch\n",
				want:  "p1\np1_more\n\np2_pre\np2\n\np3\n",
			},
			{
				name:  "repeated blank context does not duplicate file gap",
				patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n p1\n+p1_more\n \n \n p2\n p3\n*** End Patch\n",
				want:  "p1\np1_more\n\np2\n\np3\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				path := filepath.Join(dir, "f.txt")
				if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, _, err := ApplyPatch(t.Context(), testMutator(dir), tc.patch); err != nil {
					t.Fatalf("ApplyPatch failed: %v", err)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tc.want {
					t.Fatalf("got:\n%q\nwant:\n%q", string(got), tc.want)
				}
			})
		}
	})
}

func TestApplyPatch_ReportsCommittedEffectsInOrder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "drop.txt"), []byte("bye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Add File: created.txt",
		"+hello",
		"*** Update File: keep.txt",
		"*** Move to: moved.txt",
		"@@",
		"-one",
		"+ONE",
		" two",
		"*** Delete File: drop.txt",
		"*** End Patch",
		"",
	}, "\n")
	_, effects, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	want := []PatchEffect{
		{Path: "created.txt"},
		{Path: "keep.txt", Deleted: true},
		{Path: "moved.txt"},
		{Path: "drop.txt", Deleted: true},
	}
	if !slices.Equal(effects, want) {
		t.Fatalf("effects = %+v, want %+v", effects, want)
	}

	// Coalesced run where section 1 commits and section 2 mismatches must still
	// report section 1's committed write alongside the mismatch error.
	partial := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: moved.txt",
		"@@",
		"-ONE",
		"+UNO",
		"*** Update File: moved.txt",
		"@@",
		"-missing",
		"+nope",
		"*** End Patch",
		"",
	}, "\n")
	_, partialEffects, err := ApplyPatch(t.Context(), testMutator(dir), partial)
	if _, ok := errors.AsType[*PatchMismatchError](err); !ok {
		t.Fatalf("partial err = %v, want *PatchMismatchError", err)
	}
	if !slices.Equal(partialEffects, []PatchEffect{{Path: "moved.txt"}}) {
		t.Fatalf("partial effects = %+v, want moved.txt written", partialEffects)
	}

	// Update + Move whose rename fails (destination is an existing directory)
	// must return the rename error alongside the committed source write only.
	blockedDir := filepath.Join(dir, "blocked_dir")
	if err := os.Mkdir(blockedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	failedMove := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: moved.txt",
		"*** Move to: blocked_dir",
		"@@",
		"-UNO",
		"+RENAMED_FAIL",
		"*** End Patch",
		"",
	}, "\n")
	_, moveEffects, err := ApplyPatch(t.Context(), testMutator(dir), failedMove)
	if err == nil {
		t.Fatal("expected rename failure when moving onto an existing directory")
	}
	if !slices.Equal(moveEffects, []PatchEffect{{Path: "moved.txt"}}) {
		t.Fatalf("failed move effects = %+v, want only moved.txt written", moveEffects)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "moved.txt")); err != nil || !strings.Contains(string(got), "RENAMED_FAIL") {
		t.Fatalf("moved.txt = %q, err=%v; want committed write before rename failure", got, err)
	}
}

type patchFileCheck struct {
	substring string
	want      bool
}

type patchFileEditCase struct {
	name     string
	file     string
	content  string
	patch    string
	wantFile string
	checks   []patchFileCheck
}

func TestApplyPatchFileEdits(t *testing.T) {
	has := func(s string) patchFileCheck { return patchFileCheck{substring: s, want: true} }
	lacks := func(s string) patchFileCheck { return patchFileCheck{substring: s, want: false} }
	cases := []patchFileEditCase{
		{
			name:    "end_of_file_marker",
			file:    "f.txt",
			content: "line1\nline2\nline3\n",
			patch:   "*** Begin Patch\n*** Update File: f.txt\n@@ line1\n line1\n-line2\n+replaced\n line3\n*** End of File\n*** End Patch\n",
			checks:  []patchFileCheck{has("replaced"), lacks("line2")},
		},
		{
			// The file has trailing spaces and tabs mixed in.
			name:    "fuzzy_whitespace_matching",
			file:    "f.txt",
			content: "  hello world  \n  goodbye\t\n",
			patch:   "*** Begin Patch\n*** Update File: f.txt\n@@ hello\n hello world\n-goodbye\n+farewell\n*** End Patch\n",
			checks:  []patchFileCheck{has("farewell"), lacks("goodbye")},
		},
		{
			name:    "searches_whole_old_block",
			file:    "f.go",
			content: "func first() {\n\tmodel := \"openai/gpt-5\"\n\treturn model\n}\n\nfunc second() {\n\tmodel := \"openai/gpt-5\"\n\tconfig := loadConfig()\n}\n",
			patch:   "*** Begin Patch\n*** Update File: f.go\n@@\n \tmodel := \"openai/gpt-5\"\n \tconfig := loadConfig()\n+\tfastCheapModel := \"openai/gpt-5-mini\"\n }\n*** End Patch\n",
			checks: []patchFileCheck{
				lacks("func first() {\n\tmodel := \"openai/gpt-5\"\n\tfastCheapModel"),
				has("func second() {\n\tmodel := \"openai/gpt-5\"\n\tconfig := loadConfig()\n\tfastCheapModel := \"openai/gpt-5-mini\"\n}"),
			},
		},
		{
			name:    "hint_can_be_first_old_line",
			file:    "f.go",
			content: "func target() {\n\treturn oldValue\n}\n\nfunc unrelated() {\n\treturn oldValue\n}\n",
			patch:   "*** Begin Patch\n*** Update File: f.go\n@@ func unrelated() {\n func unrelated() {\n-\treturn oldValue\n+\treturn newValue\n }\n*** End Patch\n",
			checks: []patchFileCheck{
				lacks("func target() {\n\treturn newValue\n}"),
				has("func unrelated() {\n\treturn newValue\n}"),
			},
		},
		{
			name:    "sequence_search_matches_openai_leniency",
			file:    "f.go",
			content: "func f() {\n\toldCall()   \n\treturn\n}\n",
			patch:   "*** Begin Patch\n*** Update File: f.go\n@@\n \toldCall()\n \treturn\n+\t// done\n*** End Patch\n",
			checks:  []patchFileCheck{has("\toldCall()   \n\treturn\n\t// done\n")},
		},
		{
			name:    "fuzzy_match_preserves_original_context_lines",
			file:    "f.go",
			content: "func f() {\n\toldCall()   \n\treturn\n}\n",
			patch:   "*** Begin Patch\n*** Update File: f.go\n@@\n \toldCall()\n-\treturn\n+\treturn nil\n }\n*** End Patch\n",
			checks:  []patchFileCheck{has("\toldCall()   \n\treturn nil\n"), lacks("\toldCall()\n\treturn nil\n")},
		},
		{
			name:    "sequence_search_matches_internal_whitespace_fuzzily",
			file:    "f.go",
			content: "func f() {\n\tconst value    = 1\n\treturn value\n}\n",
			patch:   "*** Begin Patch\n*** Update File: f.go\n@@\n \tconst value = 1\n-\treturn value\n+\treturn value + 1\n }\n*** End Patch\n",
			checks:  []patchFileCheck{has("\tconst value    = 1\n\treturn value + 1\n")},
		},
		{
			name:    "multi_hunk_single_file",
			file:    "f.txt",
			content: "alpha\nbeta\ngamma\ndelta\nepsilon\n",
			patch:   "*** Begin Patch\n*** Update File: f.txt\n@@ alpha\n alpha\n-beta\n+BETA\n@@ delta\n delta\n-epsilon\n+EPSILON\n*** End Patch\n",
			checks:  []patchFileCheck{has("BETA"), has("EPSILON"), has("gamma")},
		},
		{
			// The file uses straight quotes and the patch uses curly quotes.
			name:    "fuzzy_match_unicode_quotes",
			file:    "test.go",
			content: "fmt.Println(\"hello world\")\n",
			patch:   "*** Begin Patch\n*** Update File: test.go\n@@\n-fmt.Println(\u201Chello world\u201D)\n+fmt.Println(\"goodbye world\")\n*** End Patch\n",
			checks:  []patchFileCheck{has("goodbye world"), lacks("hello world")},
		},
		{
			// The blank context line is written with no leading space.
			name:     "keeps_bare_blank_context_line",
			file:     "a.go",
			content:  "first\n\nsecond\nthird\n",
			patch:    "*** Begin Patch\n*** Update File: a.go\n@@\n first\n\n-second\n+SECOND\n third\n*** End Patch\n",
			wantFile: "first\n\nSECOND\nthird\n",
		},
		{
			// Blank lines after the last hunk line are separators, not context: if
			// they counted, the hunk would demand a blank line after "two" that the
			// patch never described and the replacement would grow an extra one.
			name:     "trailing_empty_line_is_not_context",
			file:     "a.go",
			content:  "one\ntwo\n\nthree\n",
			patch:    "*** Begin Patch\n*** Update File: a.go\n@@\n one\n-two\n+TWO\n\n\n*** End Patch\n",
			wantFile: "one\nTWO\n\nthree\n",
		},
		{
			name:     "blank_line_after_hunk_marker_is_context",
			file:     "a.go",
			content:  "x\n\nfunc f() {\n}\n",
			patch:    "*** Begin Patch\n*** Update File: a.go\n@@\n\n func f() {\n+\tbody()\n }\n*** End Patch\n",
			wantFile: "x\n\nfunc f() {\n\tbody()\n}\n",
		},
		{
			// A hunk whose only old line is a bare blank anchors on the first blank
			// line at or after the current position, exactly as a " " context line does.
			name:     "blank_only_hunk_anchors_on_blank_line",
			file:     "a.go",
			content:  "a\n\nb\n",
			patch:    "*** Begin Patch\n*** Update File: a.go\n@@\n\n+new\n*** End Patch\n",
			wantFile: "a\n\nnew\nb\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.file)
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ApplyPatch(t.Context(), testMutator(dir), tc.patch); err != nil {
				t.Fatalf("ApplyPatch: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantFile != "" && string(got) != tc.wantFile {
				t.Fatalf("file = %q, want %q", got, tc.wantFile)
			}
			for _, check := range tc.checks {
				contained := strings.Contains(string(got), check.substring)
				if contained != check.want {
					t.Fatalf("file %q contains %q = %v, want %v", got, check.substring, contained, check.want)
				}
			}
		})
	}
}

type patchMismatchCase struct {
	name         string
	file         string
	content      string
	patch        string
	wantHunkLine int
	wantWant     string
	wantGot      string
	wantLine     int
	wantGotEOF   bool
}

func TestApplyPatchMismatchReport(t *testing.T) {
	cases := []patchMismatchCase{
		{
			name:         "context_mismatch_reports_context_and_candidates",
			file:         "f.go",
			content:      "func first() {\n\tmodel := \"openai/gpt-5\"\n\treturn model\n}\n\nfunc second() {\n\tgot, err := resolve()\n\tif err != nil {\n\t\treturn err\n\t}\n\tmodel := \"openai/gpt-5\"\n\treturn model\n}\n",
			patch:        "*** Begin Patch\n*** Update File: f.go\n@@\n \tgot, err := resolve()\n \tmodel := \"openai/gpt-5\"\n+\tfastCheapModel := \"openai/gpt-5-mini\"\n*** End Patch\n",
			wantHunkLine: 1,
			wantWant:     "\tmodel := \"openai/gpt-5\"",
			wantGot:      "\tif err != nil {",
			wantLine:     8,
		},
		{
			name:         "delete_mismatch_reports_full_block_candidate",
			file:         "hook_test.go",
			content:      "func before() {\n\tclose(done)\n}\n\nfunc target() {\n\tdefer sess.Close()\n\tclose(done)\n}\n",
			patch:        "*** Begin Patch\n*** Update File: hook_test.go\n@@\n func target() {\n-\tclose(done)\n+\tclose(complete)\n }\n*** End Patch\n",
			wantHunkLine: 1,
			wantWant:     "\tclose(done)",
			wantGot:      "\tdefer sess.Close()",
			wantLine:     6,
		},
		{
			name:         "mismatch_reports_first_differing_line",
			file:         "a.go",
			content:      "alpha\nbeta\ngamma\ndelta\n",
			patch:        "*** Begin Patch\n*** Update File: a.go\n@@\n alpha\n beta\n-GAMMA\n+gamma2\n delta\n*** End Patch\n",
			wantHunkLine: 2,
			wantWant:     "GAMMA",
			wantGot:      "gamma",
			wantLine:     3,
		},
		{
			name:         "mismatch_at_end_of_file_reports_eof",
			file:         "a.go",
			content:      "alpha\nbeta\n",
			patch:        "*** Begin Patch\n*** Update File: a.go\n@@\n alpha\n beta\n-gamma\n+delta\n*** End Patch\n",
			wantHunkLine: 2,
			wantWant:     "gamma",
			wantLine:     0,
			wantGotEOF:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := ApplyPatch(t.Context(), testMutator(dir), tc.patch)
			var mm *PatchMismatchError
			if !errors.As(err, &mm) {
				t.Fatalf("err = %v, want *PatchMismatchError", err)
			}
			if mm.HunkLine != tc.wantHunkLine || mm.Want != tc.wantWant || mm.Got != tc.wantGot ||
				mm.Line != tc.wantLine || mm.GotEOF != tc.wantGotEOF {
				t.Fatalf("mismatch = {HunkLine:%d Want:%q Got:%q Line:%d GotEOF:%v}, want {%d %q %q %d %v}",
					mm.HunkLine, mm.Want, mm.Got, mm.Line, mm.GotEOF,
					tc.wantHunkLine, tc.wantWant, tc.wantGot, tc.wantLine, tc.wantGotEOF)
			}
		})
	}
}

func TestApplyPatchConfinedRejectsPathsOutsideRoot(t *testing.T) {
	cases := []struct {
		name    string
		patches []string
	}{
		{
			name: "confined_rejects_path_traversal_and_absolute_paths",
			patches: []string{
				"*** Begin Patch\n*** Add File: ../x.txt\n+nope\n*** End Patch\n",
				"*** Begin Patch\n*** Add File: /abs.txt\n+nope\n*** End Patch\n",
			},
		},
		{
			name: "confined_rejects_absolute_path_outside_root",
			patches: []string{
				"*** Begin Patch\n*** Add File: /etc/shadow\n+nope\n*** End Patch\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, patch := range tc.patches {
				if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
					t.Fatalf("expected error for patch:\n%s", patch)
				}
			}
		})
	}
}
