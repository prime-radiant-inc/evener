package tool

import (
	"os"
	"path/filepath"
	"testing"
)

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
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			if _, _, err := ApplyPatch(t.Context(), testMutator(dir), tc.patch); err == nil {
				t.Fatalf("expected error for patch:\n%s", tc.patch)
			}
		})
	}
}

// addFileOp.apply returns the MkdirAll error when a path component is an
// existing regular file.
func TestW3Sub_ApplyPatch_AddFile_MkdirAllError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blocker"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed blocker file: %v", err)
	}
	patch := "*** Begin Patch\n*** Add File: blocker/child.txt\n+hello\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected MkdirAll error when parent path is a regular file")
	}
}

// addFileOp.apply returns the WriteFile error when the target path is an
// existing directory.
func TestW3Sub_ApplyPatch_AddFile_WriteFileError(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatalf("seed dir: %v", err)
	}
	patch := "*** Begin Patch\n*** Add File: adir\n+hello\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected WriteFile error when target path is a directory")
	}
}

// A confined policy rejects an update outside its root.
func TestW3Sub_ApplyPatch_UpdateTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	patch := "*** Begin Patch\n*** Update File: ../escape.txt\n@@\n-one\n+ONE\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
		t.Fatalf("expected traversal update to be rejected")
	}
}

// updateFileOp.apply falls back to searching from pos when the @@ hint
// narrows the search past the actual sequence location.
func TestW3Sub_ApplyPatch_UpdateHintFallback(t *testing.T) {
	dir := t.TempDir()
	// "apple" sits before the "HINT" line, so the hint narrows searchStart to
	// index 2 (past apple); the fallback re-search from pos=0 finds it.
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("apple\nzzz\nHINT\n"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	patch := "*** Begin Patch\n*** Update File: f.txt\n@@ HINT\n-apple\n+APPLE\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err != nil {
		t.Fatalf("hint-fallback update failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "f.txt"))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "APPLE\nzzz\nHINT\n" {
		t.Fatalf("hint-fallback result = %q", string(got))
	}
}

// updateFileOp.apply returns the WriteFile error when the target file is
// readable (ReadFile succeeds) but not writable.
func TestW3Sub_ApplyPatch_UpdateWriteFileError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root ignores file permission bits")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "ro.txt")
	if err := os.WriteFile(p, []byte("apple\n"), 0o444); err != nil {
		t.Fatalf("seed read-only file: %v", err)
	}
	patch := "*** Begin Patch\n*** Update File: ro.txt\n@@\n-apple\n+APPLE\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected WriteFile error on a read-only file")
	}
}

// A confined policy rejects a move destination outside its root.
func TestW3Sub_ApplyPatch_MoveToTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "src.txt"), []byte("apple\n"), 0o644); err != nil {
		t.Fatalf("seed src: %v", err)
	}
	patch := "*** Begin Patch\n*** Update File: src.txt\n*** Move to: ../escape.txt\n@@\n-apple\n+APPLE\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
		t.Fatalf("expected Move-to traversal to be rejected")
	}
}

// updateFileOp.apply returns the destination MkdirAll error when a Move-to
// path component is an existing regular file.
func TestW3Sub_ApplyPatch_MoveToMkdirAllError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "src.txt"), []byte("apple\n"), 0o644); err != nil {
		t.Fatalf("seed src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "blocker"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	patch := "*** Begin Patch\n*** Update File: src.txt\n*** Move to: blocker/dst.txt\n@@\n-apple\n+APPLE\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected Move-to MkdirAll error when parent is a regular file")
	}
}

// updateFileOp.apply returns the Rename error when the Move-to destination is
// an existing non-empty directory.
func TestW3Sub_ApplyPatch_MoveToRenameError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "src.txt"), []byte("apple\n"), 0o644); err != nil {
		t.Fatalf("seed src: %v", err)
	}
	dstDir := filepath.Join(dir, "dst")
	if err := os.Mkdir(dstDir, 0o755); err != nil {
		t.Fatalf("seed dst dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "occupied"), []byte("y"), 0o644); err != nil {
		t.Fatalf("seed dst dir child: %v", err)
	}
	patch := "*** Begin Patch\n*** Update File: src.txt\n*** Move to: dst\n@@\n-apple\n+APPLE\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected Rename error onto a non-empty directory")
	}
}
