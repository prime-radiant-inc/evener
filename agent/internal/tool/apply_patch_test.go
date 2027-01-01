package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
		{
			// updateFileOp.apply falls back to searching from pos when the @@ hint
			// narrows the search past the actual sequence location: "apple" sits
			// before the "HINT" line, so the hint narrows searchStart to index 2
			// (past apple), and the fallback re-search from pos=0 finds it.
			name:     "update_hint_fallback",
			file:     "f.txt",
			content:  "apple\nzzz\nHINT\n",
			patch:    "*** Begin Patch\n*** Update File: f.txt\n@@ HINT\n-apple\n+APPLE\n*** End Patch\n",
			wantFile: "APPLE\nzzz\nHINT\n",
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
		file    string
		content string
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
			// An absolute path outside the root directory is rejected.
			name: "confined_rejects_absolute_path_outside_root",
			patches: []string{
				"*** Begin Patch\n*** Add File: /etc/shadow\n+nope\n*** End Patch\n",
			},
		},
		{
			// A confined policy rejects an update outside its root.
			name: "confined_rejects_update_traversal",
			patches: []string{
				"*** Begin Patch\n*** Update File: ../escape.txt\n@@\n-one\n+ONE\n*** End Patch\n",
			},
		},
		{
			// A confined policy rejects a move destination outside its root.
			name:    "confined_rejects_move_to_traversal",
			file:    "src.txt",
			content: "apple\n",
			patches: []string{
				"*** Begin Patch\n*** Update File: src.txt\n*** Move to: ../escape.txt\n@@\n-apple\n+APPLE\n*** End Patch\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, patch := range tc.patches {
				if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
					t.Fatalf("expected error for patch:\n%s", patch)
				}
			}
		})
	}
}

func TestApplyPatchMismatchAfterMatchingPrefix(t *testing.T) {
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
		"\treturn config",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \tmodel := \"openai/gpt-5\"\n \tconfig := loadConfig()\n \tMISSING_LINE()\n+\tadded()\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err == nil {
		t.Fatal("expected patch mismatch")
	}
	assertPatchMismatch(t, err, 2, "\tMISSING_LINE()", "\treturn config", 9)
}

func TestNearestIndexesSelection(t *testing.T) {
	cases := []struct {
		name       string
		indexes    []int
		failedLine int
		limit      int
		want       []int
	}{
		{name: "passthrough len<=limit", indexes: []int{3, 1, 2}, failedLine: 0, limit: 5, want: []int{3, 1, 2}},
		{name: "prefix when no failed line", indexes: []int{10, 20, 30, 40}, failedLine: 0, limit: 2, want: []int{10, 20}},
		{name: "distance sort around failed line", indexes: []int{0, 5, 10}, failedLine: 7, limit: 2, want: []int{5, 10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nearestIndexes(tc.indexes, tc.failedLine, tc.limit)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestSeekLineSequenceTiers(t *testing.T) {
	cases := []struct {
		name    string
		lines   []string
		pattern []string
		start   int
		want    int
	}{
		{name: "empty pattern returns start", lines: []string{"a", "b"}, pattern: nil, start: 1, want: 1},
		{name: "pattern longer than lines", lines: []string{"a"}, pattern: []string{"a", "b"}, start: 0, want: -1},
		{name: "start past end", lines: []string{"a", "b", "c"}, pattern: []string{"a"}, start: 5, want: -1},
		{name: "exact match", lines: []string{"alpha", "beta", "gamma"}, pattern: []string{"beta"}, start: 0, want: 1},
		{name: "trim-right match", lines: []string{"beta  ", "x"}, pattern: []string{"beta"}, start: 0, want: 0},
		{name: "trim-both match", lines: []string{"  beta"}, pattern: []string{"beta"}, start: 0, want: 0},
		{name: "unicode-normalized match", lines: []string{"say “hi”"}, pattern: []string{"say \"hi\""}, start: 0, want: 0},
		{name: "fuzzy internal whitespace match", lines: []string{"const  value = 1"}, pattern: []string{"const value = 1"}, start: 0, want: 0},
		{name: "no match", lines: []string{"a", "b"}, pattern: []string{"zzz"}, start: 0, want: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := seekLineSequence(tc.lines, tc.pattern, tc.start); got != tc.want {
				t.Fatalf("seekLineSequence = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestIndexOfLineNormalization(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  string
		start int
		exp   int
	}{
		{name: "exact", lines: []string{"a", "b", "c"}, want: "b", start: 0, exp: 1},
		{name: "whitespace normalized", lines: []string{"a", "  b  c "}, want: "b c", start: 0, exp: 1},
		{name: "unicode normalized", lines: []string{"say “hi”"}, want: "say \"hi\"", start: 0, exp: 0},
		{name: "not found", lines: []string{"a"}, want: "zzz", start: 0, exp: -1},
		{name: "blank want returns not found", lines: []string{"a", "b"}, want: "   ", start: 0, exp: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := indexOfLine(tc.lines, tc.want, tc.start); got != tc.exp {
				t.Fatalf("indexOfLine = %d, want %d", got, tc.exp)
			}
		})
	}
}

func TestParseV4APatchErrors(t *testing.T) {
	cases := []struct {
		name    string
		patch   string
		wantSub string
	}{
		{
			name:    "missing begin patch",
			patch:   "not a patch\n",
			wantSub: "expected '*** Begin Patch'",
		},
		{
			name:    "missing end patch",
			patch:   "*** Begin Patch\n*** Add File: x.txt\n+hi",
			wantSub: "missing '*** End Patch'",
		},
		{
			name:    "add file expecting plus line",
			patch:   "*** Begin Patch\n*** Add File: x.txt\nnot a plus\n*** End Patch\n",
			wantSub: "expected '+' line",
		},
		{
			name:    "unexpected line",
			patch:   "*** Begin Patch\nrandom junk\n*** End Patch\n",
			wantSub: "unexpected line",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseV4APatch(tc.patch)
			if err == nil {
				t.Fatalf("expected error for patch %q", tc.patch)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q missing %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestLineAtBounds(t *testing.T) {
	lines := []string{"a", "b"}
	if lineAt(lines, -1) != "" {
		t.Errorf("negative idx should return empty")
	}
	if lineAt(lines, 2) != "" {
		t.Errorf("out-of-range idx should return empty")
	}
	if lineAt(lines, 1) != "b" {
		t.Errorf("in-range idx wrong")
	}
}

func TestLineMatchesModeTiers(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		mode lineMatchMode
		want bool
	}{
		{name: "exact equal", a: "x", b: "x", mode: matchExact, want: true},
		{name: "trim right", a: "x  ", b: "x", mode: matchTrimRight, want: true},
		{name: "trim both", a: "  x  ", b: "x", mode: matchTrimBoth, want: true},
		{name: "unicode normalized", a: " x ", b: "x", mode: matchUnicodeNormalized, want: true},
		{name: "fuzzy line", a: "x", b: "x", mode: matchFuzzyLine, want: true},
		{name: "unknown mode", a: "x", b: "x", mode: lineMatchMode(999), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lineMatchesMode(tc.a, tc.b, tc.mode); got != tc.want {
				t.Errorf("lineMatchesMode(%q, %q, %v) = %v, want %v", tc.a, tc.b, tc.mode, got, tc.want)
			}
		})
	}
}

func TestHintFromHunk(t *testing.T) {
	if got := hintFromHunk([]string{" one", "-two", "+TWO"}); got != "" {
		t.Errorf("hintFromHunk with no @@ = %q, want empty", got)
	}
	if got := hintFromHunk([]string{"@@ funcSig", " one"}); got != "funcSig" {
		t.Errorf("hintFromHunk = %q", got)
	}
}

func TestFormatExpectedLines(t *testing.T) {
	many := make([]string, 15)
	for i := range many {
		many[i] = "line"
	}
	out := formatExpectedLines(many)
	if !strings.Contains(out, "3 more lines omitted") {
		t.Errorf("expected omission note, got:\n%s", out)
	}

	short := formatExpectedLines([]string{"only"})
	if strings.Contains(short, "omitted") {
		t.Errorf("short list should not omit: %s", short)
	}
}

func TestMismatchLineForMissingSequence(t *testing.T) {
	cases := []struct {
		name       string
		lines      []string
		want       string
		searchFrom int
		wantLine   int
	}{
		{name: "no match fallback", lines: []string{"a", "b", "c"}, want: "zzz", searchFrom: 1, wantLine: 2},
		{name: "empty file", lines: nil, want: "x", searchFrom: 0, wantLine: 0},
		{name: "match returns one-based line", lines: []string{"a", "target", "c"}, want: "target", searchFrom: 0, wantLine: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mismatchLineForMissingSequence(tc.lines, tc.want, tc.searchFrom); got != tc.wantLine {
				t.Errorf("mismatchLineForMissingSequence = %d, want %d", got, tc.wantLine)
			}
		})
	}
}

// ApplyPatch returns an error when an Update targets a file that does not
// exist.
func TestApplyPatchUpdateMissingFile(t *testing.T) {
	dir := t.TempDir()
	patch := "*** Begin Patch\n*** Update File: nope.txt\n@@\n one\n-two\n+TWO\n three\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected error updating a missing file")
	}
}

// A confined policy rejects deletion outside its root.
func TestApplyPatchDeleteTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	patch := "*** Begin Patch\n*** Delete File: ../escape.txt\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
		t.Fatalf("expected traversal delete to be rejected")
	}
	_ = os.WriteFile(filepath.Join(dir, "gone.txt"), []byte("x\n"), 0o644)
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), "*** Begin Patch\n*** Delete File: gone.txt\n*** End Patch\n"); err != nil {
		t.Fatalf("normal delete failed: %v", err)
	}
}

// applyPatchSequential applies a patch by handing each parsed op to its own
// apply, the reference this file's coalescing is measured against: each
// operation loads its file, transforms it, and writes it back on its own
// success.
func applyPatchSequential(ctx context.Context, fm execenv.FileMutator, patch string) (string, error) {
	ops, err := parseV4APatch(patch)
	if err != nil {
		return "", err
	}
	var touched []string
	for _, op := range ops {
		paths, err := op.apply(ctx, fm)
		if err != nil {
			return "", err
		}
		touched = append(touched, paths...)
	}
	if len(touched) == 0 {
		return "no changes", nil
	}
	return "applied patch to:\n" + strings.Join(touched, "\n"), nil
}

func applyPatchOutput(ctx context.Context, fm execenv.FileMutator, patch string) (string, error) {
	out, _, err := ApplyPatch(ctx, fm, patch)
	return out, err
}

// TestApplyPatchCoalescedUpdatesMatchSequentialApply is the oracle for issue
// #6430's coalescing: for every patch, applying it coalesced must produce the
// same output string, the same error text, and the same file tree as applying
// each operation on its own. Failure cases matter most, because a mismatch at a
// later section must leave exactly what the earlier sections wrote.
func TestApplyPatchCoalescedUpdatesMatchSequentialApply(t *testing.T) {
	const base = "alpha\nbeta\ngamma\ndelta\nepsilon\n"
	cases := []struct {
		name  string
		base  string
		patch string
	}{
		{
			name:  "two update sections one file",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-epsilon\n+EPSILON\n*** End Patch\n",
		},
		{
			name:  "three update sections one file",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+BETA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** Update File: f.txt\n@@\n-delta\n+DELTA\n*** End Patch\n",
		},
		{
			name:  "later section matches an earlier section's added line",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+inserted\n*** Update File: f.txt\n@@\n-inserted\n+rewritten\n*** End Patch\n",
		},
		{
			name:  "later section matches a line the earlier one shifted",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n alpha\n+new line\n*** Update File: f.txt\n@@\n-epsilon\n+EPSILON\n*** End Patch\n",
		},
		{
			name:  "later section matches above the earlier section's edit",
			base:  "aaa\nbbb\nccc\nddd\neee\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-ddd\n+DDD\n*** Update File: f.txt\n@@\n-aaa\n+AAA\n*** End Patch\n",
		},
		{
			name:  "sections in reverse file order",
			base:  "aaa\nbbb\nccc\nddd\neee\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-eee\n+EEE\n*** Update File: f.txt\n@@\n-bbb\n+BBB\n*** End Patch\n",
		},
		{
			name:  "later section re-matches a line the earlier one already changed",
			base:  "aaa\nbbb\nccc\nddd\neee\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-ccc\n+CCC\n*** Update File: f.txt\n@@\n-ccc\n+ccc again\n*** End Patch\n",
		},
		{
			name:  "second section mismatches",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-not present\n+X\n*** End Patch\n",
		},
		{
			name:  "third section mismatches",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** Update File: f.txt\n@@\n-not present\n+X\n*** End Patch\n",
		},
		{
			name:  "first section mismatches",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-not present\n+X\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** End Patch\n",
		},
		{
			name:  "run interrupted by another path",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: g.txt\n@@\n+added to g\n*** Update File: f.txt\n@@\n-epsilon\n+EPSILON\n*** End Patch\n",
		},
		{
			name:  "run interrupted by an add of the same path",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Add File: f.txt\n+replaced whole file\n*** Update File: f.txt\n@@\n-replaced whole file\n+and again\n*** End Patch\n",
		},
		{
			name:  "first section carries Move to, next names the old path",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n*** Move to: moved.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-beta\n+BETA\n*** End Patch\n",
		},
		{
			name:  "line ending in a stray carriage return across sections",
			base:  "alpha\r\r\nbeta\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+BETA\n*** Update File: f.txt\n@@\n+tail\n*** End Patch\n",
		},
		{
			name:  "hunk adds a line ending in a carriage return, then another section",
			base:  "alpha\nbeta\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\r\n*** Update File: f.txt\n@@\n-beta\n+BETA\n*** End Patch\n",
		},
		{
			name:  "later section of a moved file",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n*** Move to: moved.txt\n@@\n-epsilon\n+EPSILON\n*** Update File: moved.txt\n@@\n-BETA\n+beta\n*** End Patch\n",
		},
		{
			name:  "no final newline preserved across sections",
			base:  "alpha\nbeta\ngamma",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** End Patch\n",
		},
		{
			name:  "pure add sections",
			base:  base,
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n+prepended\n*** Update File: f.txt\n@@\n+appended tail\n*** End Patch\n",
		},
		{
			name:  "CRLF file normalized once across sections",
			base:  "alpha\r\nbeta\r\ngamma\r\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** End Patch\n",
		},
		{
			name:  "section empties the file, next anchors on its blank line",
			base:  "only\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-only\n*** Update File: f.txt\n@@\n\n+after\n*** End Patch\n",
		},
		{
			name:  "trailing added blank line with no final newline",
			base:  "alpha\nbeta",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** End Patch\n",
		},
		{
			name:  "trailing added blank line then an append",
			base:  "alpha\nbeta",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+\n*** Update File: f.txt\n@@\n alpha\n+appended\n*** End Patch\n",
		},
		{
			name:  "blank context lines across sections",
			base:  "a\n\nb\n\nc\n",
			patch: "*** Begin Patch\n*** Update File: f.txt\n@@\n a\n\n+between\n*** Update File: f.txt\n@@\n b\n\n+after b\n*** End Patch\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := runPatchOnFixture(t, tc.base, tc.patch, applyPatchSequential)
			got := runPatchOnFixture(t, tc.base, tc.patch, applyPatchOutput)
			if got.outcome != want.outcome {
				t.Errorf("outcome = %q, want %q", got.outcome, want.outcome)
			}
			if !apatch_treeEqual(got.tree, want.tree) {
				t.Errorf("file tree = %v, want %v", got.tree, want.tree)
			}
		})
	}
}

// FuzzApatchCoalescedMatchesSequential drives the same differential oracle as
// TestApplyPatchCoalescedUpdatesMatchSequentialApply over arbitrary patch text
// and base contents: every patch must coalesce to exactly what applying its
// operations one at a time produces — the same output string, error text, and
// file tree — and must not panic.
func FuzzApatchCoalescedMatchesSequential(f *testing.F) {
	for _, s := range apatch_seeds() {
		f.Add(s.patch, s.base)
	}
	// The shared seeds all name file.txt, which this harness does not create, so
	// they never reach a successful update. These name f.txt and carry
	// consecutive sections on it, the case coalescing exists for.
	for _, s := range []struct{ patch, base string }{
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** End Patch\n", "alpha\nbeta\ngamma\n"},
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+BETA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** Update File: f.txt\n@@\n-delta\n+DELTA\n*** End Patch\n", "alpha\nbeta\ngamma\ndelta\n"},
		// A later section matching a line the earlier one added.
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-beta\n+inserted\n*** Update File: f.txt\n@@\n-inserted\n+rewritten\n*** End Patch\n", "alpha\nbeta\ngamma\n"},
		// A later section matching above the earlier one's edit.
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** End Patch\n", "alpha\nbeta\ngamma\n"},
		// A later section that cannot match, so the earlier ones write back.
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-not present\n+X\n*** End Patch\n", "alpha\nbeta\ngamma\n"},
		// A run ended by a Move to, and a run ended by another path.
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n*** Move to: g.txt\n@@\n-g one\n+G ONE\n*** End Patch\n", "alpha\nbeta\ngamma\n"},
		{"*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: g.txt\n@@\n-g one\n+G ONE\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** End Patch\n", "alpha\nbeta\ngamma\n"},
	} {
		f.Add(s.patch, s.base)
	}
	f.Fuzz(func(t *testing.T, patch, base string) {
		want := runPatchOnFixture(t, base, patch, applyPatchSequential)
		got := runPatchOnFixture(t, base, patch, applyPatchOutput)
		if got.outcome != want.outcome {
			t.Fatalf("coalesced apply diverges from sequential apply\n  coalesced:  %q\n  sequential: %q\n  patch=%q base=%q", got.outcome, want.outcome, patch, base)
		}
		if !apatch_treeEqual(got.tree, want.tree) {
			t.Fatalf("coalesced apply produced a different file tree\n  coalesced:  %v\n  sequential: %v\n  patch=%q base=%q", got.tree, want.tree, patch, base)
		}
	})
}

// TestApplyPatchCoalescedWriteBackFailureMatchesSequential pins the error a
// coalesced run reports when it cannot write back the sections that completed:
// applying one section at a time wrote each before the next ran, so the write
// failure came first and must still come first here, not the later section's
// hunk mismatch.
func TestApplyPatchCoalescedWriteBackFailureMatchesSequential(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-not present\n+X\n*** End Patch\n"
	readOnlyMutator := func(t *testing.T) execenv.FileMutator {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return execenv.NewLocalExecutionEnvironment(dir).SetFs(afero.NewReadOnlyFs(afero.NewOsFs()))
	}
	_, wantErr := applyPatchSequential(context.Background(), readOnlyMutator(t), patch)
	_, _, gotErr := ApplyPatch(context.Background(), readOnlyMutator(t), patch)
	if wantErr == nil || gotErr == nil {
		t.Fatalf("expected both appliers to fail, got sequential=%v coalesced=%v", wantErr, gotErr)
	}
	if gotErr.Error() != wantErr.Error() {
		t.Errorf("error = %q, want %q", gotErr, wantErr)
	}
}

// cancellingMutator cancels its caller's context as the first read returns, so
// a run of sections sees the cancellation before its second section.
type cancellingMutator struct {
	execenv.FileMutator
	cancel context.CancelFunc
	reads  int
}

func (m *cancellingMutator) ReadFileRawCtx(ctx context.Context, path string) ([]byte, error) {
	m.reads++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := m.ReadFileRaw(path)
	if m.reads == 1 {
		m.cancel()
	}
	return b, err
}

// TestApplyPatchCoalescedCancelMatchesSequential pins that a cancellation
// arriving between two sections is observed, not swallowed by the run's single
// read: applied one at a time, the second section's read reports it, so the
// second section's work must not reach the disk here either.
func TestApplyPatchCoalescedCancelMatchesSequential(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: f.txt\n@@\n-alpha\n+ALPHA\n*** Update File: f.txt\n@@\n-gamma\n+GAMMA\n*** End Patch\n"
	run := func(apply func(context.Context, execenv.FileMutator, string) (string, error)) (patchFixtureOutcome, int, error) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fm := &cancellingMutator{FileMutator: testMutator(dir), cancel: cancel}
		out, err := apply(ctx, fm, patch)
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		return patchFixtureOutcome{outcome: out + "\x00" + errText, tree: apatch_snapshotTree(t, dir)}, fm.reads, err
	}
	want, wantReads, wantErr := run(applyPatchSequential)
	got, gotReads, gotErr := run(applyPatchOutput)
	if got.outcome != want.outcome {
		t.Errorf("outcome = %q, want %q", got.outcome, want.outcome)
	}
	if !apatch_treeEqual(got.tree, want.tree) {
		t.Errorf("file tree = %v, want %v", got.tree, want.tree)
	}
	if wantReads != 2 {
		t.Errorf("sequential reads = %d, want 2", wantReads)
	}
	if !errors.Is(wantErr, context.Canceled) {
		t.Errorf("sequential error = %v, want %v", wantErr, context.Canceled)
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Errorf("coalesced error = %v, want %v", gotErr, context.Canceled)
	}
	if gotReads != 1 {
		t.Errorf("coalesced reads = %d, want 1", gotReads)
	}
}

// TestPatchFileStateRereadMatchesARead pins reread's invariant: the state a
// coalesced run carries between sections must be the state a section that wrote
// and re-read the file itself would have started from. Each state writes
// itself, is read back the way loadPatchFileState reads, and must agree with
// reread.
func TestPatchFileStateRereadMatchesARead(t *testing.T) {
	// Every state over these lines and both final-newline settings, so the
	// empty-line, CR, and no-final-newline forms are all covered.
	elements := []string{"", "a", "\r", "a\r", "\r\r"}
	var states []patchFileState
	for n := 0; n <= 3; n++ {
		var build func(prefix []string)
		build = func(prefix []string) {
			if len(prefix) == n {
				for _, finalNL := range []bool{false, true} {
					states = append(states, patchFileState{lines: append([]string(nil), prefix...), finalNL: finalNL})
				}
				return
			}
			for _, element := range elements {
				build(append(prefix, element))
			}
		}
		build(nil)
	}
	for _, state := range states {
		text := state.text()
		got := state.reread()
		path := filepath.Join(t.TempDir(), "f.txt")
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		read, err := loadPatchFileState(context.Background(), testMutator(filepath.Dir(path)), "f.txt")
		if err != nil {
			t.Fatalf("load after writing %q: %v", text, err)
		}
		if strings.Join(got.lines, "\x00") != strings.Join(read.lines, "\x00") || got.finalNL != read.finalNL {
			t.Errorf("reread(%q) = %q finalNL=%v, but a read gives %q finalNL=%v",
				text, got.lines, got.finalNL, read.lines, read.finalNL)
		}
	}
}

// patchFixtureOutcome is everything one applier's run is compared on: its
// output string with the error text, and the resulting file tree.
type patchFixtureOutcome struct {
	outcome string
	tree    map[string]string
}

// runPatchOnFixture seeds a fresh confined fixture with base, applies patch with
// apply, and returns the outcome to compare. The mutator is confined because the
// patch text is fuzzed, so an absolute or ".." path is refused instead of
// touching the filesystem outside the fixture. The root is named "workspace"
// because a sandbox denial quotes filepath.Base(root): the two runs compare
// error text, so the basename must not be the borrowed t.TempDir() counter.
func runPatchOnFixture(t *testing.T, base, patch string, apply func(context.Context, execenv.FileMutator, string) (string, error)) patchFixtureOutcome {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "g.txt"), []byte("g one\ng two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := apply(context.Background(), confinedPatchMutator(t, dir), patch)
	errText := ""
	if err != nil {
		// Each run gets its own temp dir, and a diagnostic embeds the absolute
		// path it opened; compare the message SHAPE, as the apatch fuzz
		// harness does, not the incidental fixture path.
		errText = strings.ReplaceAll(err.Error(), dir, "<root>")
	}
	return patchFixtureOutcome{outcome: out + "\x00" + errText, tree: apatch_snapshotTree(t, dir)}
}

// The apply methods reach the filesystem through the os package directly, so
// their MkdirAll/WriteFile/Rename error arms are exercised with real
// filesystem shapes (a file where a directory is expected, a read-only file,
// a rename onto a non-empty directory) inside an isolated t.TempDir.

func TestApplyPatchFilesystemErrors(t *testing.T) {
	write := func(t *testing.T, path, content string, perm os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), perm); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	cases := []struct {
		name  string
		skip  func(t *testing.T)
		setup func(t *testing.T, dir string)
		patch string
	}{
		{
			// addFileOp.apply returns the MkdirAll error when a path component is
			// an existing regular file.
			name: "add_file_parent_is_file",
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "blocker"), "x", 0o644)
			},
			patch: "*** Begin Patch\n*** Add File: blocker/child.txt\n+hello\n*** End Patch\n",
		},
		{
			// addFileOp.apply returns the WriteFile error when the target path is
			// an existing directory.
			name: "add_file_target_is_dir",
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
					t.Fatalf("seed dir: %v", err)
				}
			},
			patch: "*** Begin Patch\n*** Add File: adir\n+hello\n*** End Patch\n",
		},
		{
			// updateFileOp.apply returns the WriteFile error when the target file is
			// readable (ReadFile succeeds) but not writable.
			name: "update_read_only_file",
			skip: func(t *testing.T) {
				if os.Geteuid() == 0 {
					t.Skip("running as root ignores file permission bits")
				}
			},
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "ro.txt"), "apple\n", 0o444)
			},
			patch: "*** Begin Patch\n*** Update File: ro.txt\n@@\n-apple\n+APPLE\n*** End Patch\n",
		},
		{
			// updateFileOp.apply returns the destination MkdirAll error when a Move-to
			// path component is an existing regular file.
			name: "move_to_parent_is_file",
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "src.txt"), "apple\n", 0o644)
				write(t, filepath.Join(dir, "blocker"), "x", 0o644)
			},
			patch: "*** Begin Patch\n*** Update File: src.txt\n*** Move to: blocker/dst.txt\n@@\n-apple\n+APPLE\n*** End Patch\n",
		},
		{
			// updateFileOp.apply returns the Rename error when the Move-to destination is
			// an existing non-empty directory.
			name: "move_to_non_empty_dir",
			setup: func(t *testing.T, dir string) {
				write(t, filepath.Join(dir, "src.txt"), "apple\n", 0o644)
				dstDir := filepath.Join(dir, "dst")
				if err := os.Mkdir(dstDir, 0o755); err != nil {
					t.Fatalf("seed dst dir: %v", err)
				}
				write(t, filepath.Join(dstDir, "occupied"), "y", 0o644)
			},
			patch: "*** Begin Patch\n*** Update File: src.txt\n*** Move to: dst\n@@\n-apple\n+APPLE\n*** End Patch\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != nil {
				tc.skip(t)
			}
			dir := t.TempDir()
			tc.setup(t, dir)
			if _, _, err := ApplyPatch(t.Context(), testMutator(dir), tc.patch); err == nil {
				t.Fatalf("expected error for patch:\n%s", tc.patch)
			}
		})
	}
}

// sandboxedApplyEnv builds a LocalExecutionEnvironment rooted at a fresh worktree
// beneath a fake home, carrying the resolved policy for mode. apply_patch drives
// real files through the full chain (ApplyPatch -> FileMutator -> sandboxFS); the
// enforcement here is reached by internal construction, not the feature-gated
// --sandbox flag.
func sandboxedApplyEnv(t *testing.T, mode sandbox.Mode) (env *execenv.LocalExecutionEnvironment, home, worktree string) {
	t.Helper()
	home = t.TempDir()
	worktree = filepath.Join(home, "project")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	host := sandbox.HostFacts{
		OS: "linux", Home: home,
		BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true,
	}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve(%v): %v", mode, err)
	}
	env = execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	t.Cleanup(env.Cleanup)
	return env, home, worktree
}

func applyDenied(t *testing.T, env execenv.FileMutator, patch, whatf string) {
	t.Helper()
	_, _, err := ApplyPatch(t.Context(), env, patch)
	if err == nil {
		t.Fatalf("%s: expected a denial, got nil", whatf)
	}
	if _, ok := errors.AsType[*sandbox.DeniedError](err); !ok {
		t.Fatalf("%s: expected *sandbox.DeniedError, got %T: %v", whatf, err, err)
	}
}

// Add, Update and Move succeed within the worktree under workspace-write,
// going through the race-safe layer.
func TestApplyPatchSandbox_InWorktreeWorks(t *testing.T) {
	env, _, worktree := sandboxedApplyEnv(t, sandbox.ModeWorkspaceWrite)
	if err := os.WriteFile(filepath.Join(worktree, "a.txt"), []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n" +
		"*** Add File: sub/b.txt\n+hello\n+world\n" +
		"*** Update File: a.txt\n@@\n one\n-two\n+TWO\n three\n" +
		"*** Update File: sub/b.txt\n*** Move to: sub/c.txt\n@@\n hello\n world\n" +
		"*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), env, patch); err != nil {
		t.Fatalf("in-worktree apply_patch: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(worktree, "a.txt")); string(got) != "one\nTWO\nthree\n" {
		t.Errorf("a.txt = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(worktree, "sub", "c.txt")); string(got) != "hello\nworld\n" {
		t.Errorf("moved c.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(worktree, "sub", "b.txt")); err == nil {
		t.Error("b.txt should have been moved away")
	}
}

// When the worktree sits under a symlinked ancestor, sandbox.Resolve
// canonicalizes the writable roots (via ClassifyWorkspace's EvalSymlinks — e.g.
// macOS /var → /private/var, or here `link` → `realdir`) while the env spells the
// write target through the symlinked ancestor. An in-worktree write succeeds
// (containment tolerates the ancestor-spelling difference) and an
// out-of-worktree write is denied (containment stays strict).
func TestApplyPatchSandbox_SymlinkedAncestor(t *testing.T) {
	base := t.TempDir()
	realParent := filepath.Join(base, "realdir")
	home := filepath.Join(base, "home")
	for _, d := range []string{realParent, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// link → realdir, so the worktree spelled through `link` reaches the real dir
	// through a symlinked ancestor component (the /var → /private/var analogue).
	if err := os.Symlink(realParent, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(base, "link", "wt")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// The resolver's writable root is canonical (under realdir) while the env's
	// root is the symlinked spelling (under link).
	if !strings.Contains(rp.FileTool.WriteRoots[0], "realdir") {
		t.Fatalf("expected a canonicalized (realdir) write root, got %v", rp.FileTool.WriteRoots)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	t.Cleanup(env.Cleanup)

	// (a) An in-worktree write SUCCEEDS despite the symlinked-ancestor spelling.
	if _, _, err := ApplyPatch(t.Context(), env, "*** Begin Patch\n*** Add File: sub/b.txt\n+hello\n+world\n*** End Patch\n"); err != nil {
		t.Fatalf("in-worktree apply_patch under a symlinked ancestor: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(worktree, "sub", "b.txt")); string(got) != "hello\nworld\n" {
		t.Errorf("b.txt = %q", got)
	}

	// (b) An out-of-worktree write is still DENIED (containment stays strict).
	applyDenied(t, env, "*** Begin Patch\n*** Add File: "+filepath.Join(home, "evil.txt")+"\n+x\n*** End Patch\n", "out-of-worktree Add under a symlinked ancestor")
	if _, err := os.Stat(filepath.Join(home, "evil.txt")); err == nil {
		t.Error("a denied out-of-worktree write leaked a file")
	}
}

// Every op targeting outside the worktree — via ../, an absolute out-of-root
// path, or a symlinked component — is denied and creates or leaks nothing
// outside.
func TestApplyPatchSandbox_EscapesDenied(t *testing.T) {
	env, home, worktree := sandboxedApplyEnv(t, sandbox.ModeWorkspaceWrite)

	// A symlinked component escaping the root.
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(worktree, "link")); err != nil {
		t.Fatal(err)
	}
	// A file to move, and one to attempt to read/patch.
	if err := os.WriteFile(filepath.Join(worktree, "src.txt"), []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	applyDenied(t, env, "*** Begin Patch\n*** Add File: ../evil.txt\n+x\n*** End Patch\n", "Add via ../")
	applyDenied(t, env, "*** Begin Patch\n*** Add File: "+filepath.Join(home, "abs-evil.txt")+"\n+x\n*** End Patch\n", "Add via absolute out-of-root")
	applyDenied(t, env, "*** Begin Patch\n*** Add File: link/planted.txt\n+x\n*** End Patch\n", "Add via symlinked component")
	applyDenied(t, env, "*** Begin Patch\n*** Update File: src.txt\n*** Move to: ../moved.txt\n@@\n-data\n+data2\n*** End Patch\n", "Move to ../")

	// Nothing landed outside the worktree.
	for _, p := range []string{
		filepath.Join(home, "evil.txt"),
		filepath.Join(home, "abs-evil.txt"),
		filepath.Join(outside, "planted.txt"),
		filepath.Join(home, "moved.txt"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("a denied apply_patch op leaked a file outside the worktree: %s", p)
		}
	}
	// src.txt was not moved away (the failed Move is a denial before rename).
	if _, err := os.Stat(filepath.Join(worktree, "src.txt")); err != nil {
		t.Errorf("src.txt should be untouched after a denied move: %v", err)
	}
}

func TestApplyPatchSandboxDenylistRejectsUpdates(t *testing.T) {
	cases := []struct {
		name       string
		viaSymlink bool
		wantMasked bool
	}{
		{
			// An Update naming a direct (non-symlink) absolute path inside a
			// denylisted directory is refused by the masked-path check.
			name:       "direct_absolute_path",
			wantMasked: true,
		},
		{
			// An Update that reads through a symlink into a denylisted directory is
			// refused by the symlink-refusal path, distinct from the direct
			// masked-path check.
			name:       "via_symlink",
			viaSymlink: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, home, worktree := sandboxedApplyEnv(t, sandbox.ModeWorkspaceWrite)
			ssh := filepath.Join(home, ".ssh")
			if err := os.MkdirAll(ssh, 0o700); err != nil {
				t.Fatal(err)
			}
			key := filepath.Join(ssh, "id_rsa")
			if err := os.WriteFile(key, []byte("KEY\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			target := key
			if tc.viaSymlink {
				if err := os.Symlink(ssh, filepath.Join(worktree, "keys")); err != nil {
					t.Fatal(err)
				}
				target = "keys/id_rsa"
			}
			patch := "*** Begin Patch\n*** Update File: " + target + "\n@@\n-KEY\n+PWNED\n*** End Patch\n"
			_, _, err := ApplyPatch(t.Context(), env, patch)
			var denied *sandbox.DeniedError
			if !errors.As(err, &denied) {
				t.Fatalf("Update of a denylisted path: want *sandbox.DeniedError, got %T: %v", err, err)
			}
			if tc.wantMasked && !strings.Contains(denied.Reason, "masked") {
				t.Errorf("want a MASKED denial (not e.g. symlink), got reason %q", denied.Reason)
			}
			if got, _ := os.ReadFile(key); string(got) != "KEY\n" {
				t.Errorf("denylisted key was modified: %q", got)
			}
		})
	}
}

// apply_patch cannot plant a git hook or rewrite git config — those surfaces
// are write-protected by the resolved policy even inside the writable worktree.
func TestApplyPatchSandbox_GitHookProtected(t *testing.T) {
	if _, err := os.Stat("/dev/null"); err != nil {
		t.Skip("needs a unix host")
	}
	home := t.TempDir()
	worktree := t.TempDir()
	// A real git repo so the resolved policy carries Git.ProtectedPaths.
	initGitRepo(t, worktree)
	host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	t.Cleanup(env.Cleanup)

	applyDenied(t, env, "*** Begin Patch\n*** Add File: .git/hooks/post-checkout\n+#!/bin/sh\n+echo pwned\n*** End Patch\n", "apply_patch plant a git hook")
	if _, err := os.Stat(filepath.Join(worktree, ".git", "hooks", "post-checkout")); err == nil {
		t.Error("a hook was planted despite the protected denial")
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if cmdOut, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, cmdOut)
	}
}

// Read-only mode denies every mutating op (Add/Update/Delete), leaving files
// untouched.
func TestApplyPatchSandbox_ReadOnlyDeniesMutations(t *testing.T) {
	env, _, worktree := sandboxedApplyEnv(t, sandbox.ModeReadOnly)
	if err := os.WriteFile(filepath.Join(worktree, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "d.txt"), []byte("bye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	applyDenied(t, env, "*** Begin Patch\n*** Add File: new.txt\n+x\n*** End Patch\n", "read-only Add")
	applyDenied(t, env, "*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+ONE\n*** End Patch\n", "read-only Update")
	applyDenied(t, env, "*** Begin Patch\n*** Delete File: d.txt\n*** End Patch\n", "read-only Delete")

	if got, _ := os.ReadFile(filepath.Join(worktree, "a.txt")); string(got) != "one\n" {
		t.Errorf("read-only mode mutated a.txt: %q", got)
	}
	if _, err := os.Stat(filepath.Join(worktree, "d.txt")); err != nil {
		t.Error("read-only Delete removed the file")
	}
	if _, err := os.Stat(filepath.Join(worktree, "new.txt")); err == nil {
		t.Error("read-only Add created a file")
	}
}

// benchPatchFileLines is the size of the file the patch benchmarks rewrite: a
// generated source file large enough that one whole-file read, split, join and
// write per update operation dominates the hunk work.
const benchPatchFileLines = 50_000

// benchPatchFile writes a generated source file of lines numbered lines and
// returns its path and bytes.
func benchPatchFile(b *testing.B, dir string, lines int) (string, []byte) {
	b.Helper()
	var sb strings.Builder
	sb.Grow(lines * 48)
	for i := range lines {
		fmt.Fprintf(&sb, "line %06d: return value%06d from the generated body\n", i, i)
	}
	content := []byte(sb.String())
	path := filepath.Join(dir, "large.go")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		b.Fatalf("seed %s: %v", path, err)
	}
	return path, content
}

// benchHunkAt returns a one-line replacement hunk for line i of the benchmark
// file, at the spacing the file was generated with.
func benchHunkAt(i int) string {
	return fmt.Sprintf("-line %06d: return value%06d from the generated body\n"+
		"+line %06d: replaced value%06d in the generated body\n", i, i, i, i)
}

// benchManyUpdateOpsPatch builds a patch with one *** Update File: section per
// line in at, each a single small hunk. This is the shape issue #6430 measures:
// N operations on one file, each of which used to rebuild the whole file.
func benchManyUpdateOpsPatch(at []int) string {
	var sb strings.Builder
	sb.WriteString("*** Begin Patch\n")
	for _, i := range at {
		sb.WriteString("*** Update File: large.go\n@@\n")
		sb.WriteString(benchHunkAt(i))
	}
	sb.WriteString("*** End Patch\n")
	return sb.String()
}

// benchManyHunksOneOpPatch builds a patch with one *** Update File: section
// holding one hunk per line in at, which must be ascending.
func benchManyHunksOneOpPatch(at []int) string {
	var sb strings.Builder
	sb.WriteString("*** Begin Patch\n*** Update File: large.go\n")
	for _, i := range at {
		sb.WriteString("@@\n")
		sb.WriteString(benchHunkAt(i))
	}
	sb.WriteString("*** End Patch\n")
	return sb.String()
}

// benchPatchTargets are the lines the patch benchmarks replace, spread through
// the file so no hunk lands next to another.
func benchPatchTargets(n int) []int {
	at := make([]int, 0, n)
	step := benchPatchFileLines / (n + 1)
	for i := 1; i <= n; i++ {
		at = append(at, i*step)
	}
	return at
}

// benchmarkPatchRestoringFile runs apply over a file restored before every
// iteration. The restore is outside the timed section because no caller of
// apply_patch pays it: it only puts the benchmark's input back.
func benchmarkPatchRestoringFile(b *testing.B, patch string) {
	b.Helper()
	dir := b.TempDir()
	path, content := benchPatchFile(b, dir, benchPatchFileLines)
	fm := testMutator(dir)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		if err := os.WriteFile(path, content, 0o644); err != nil {
			b.Fatalf("restore %s: %v", path, err)
		}
		b.StartTimer()
		if _, _, err := ApplyPatch(ctx, fm, patch); err != nil {
			b.Fatalf("ApplyPatch: %v", err)
		}
	}
}

// BenchmarkApplyPatchOneHunkLargeFile measures a single small hunk in a large
// file: one operation's unavoidable whole-file read and write.
func BenchmarkApplyPatchOneHunkLargeFile(b *testing.B) {
	benchmarkPatchRestoringFile(b, benchManyUpdateOpsPatch(benchPatchTargets(1)))
}

// BenchmarkApplyPatchManyUpdateOpsLargeFile measures eight *** Update File:
// sections on the same large file. Before issue #6430's fix each section read,
// split, joined and wrote the whole file again.
func BenchmarkApplyPatchManyUpdateOpsLargeFile(b *testing.B) {
	benchmarkPatchRestoringFile(b, benchManyUpdateOpsPatch(benchPatchTargets(8)))
}

// BenchmarkApplyPatchManyHunksOneOpLargeFile measures one *** Update File:
// section holding eight hunks, which already shared one read and one write; it
// isolates the per-hunk search cost the fix does not change.
func BenchmarkApplyPatchManyHunksOneOpLargeFile(b *testing.B) {
	benchmarkPatchRestoringFile(b, benchManyHunksOneOpPatch(benchPatchTargets(8)))
}
