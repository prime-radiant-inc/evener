package execenv

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// processRuntimeSessionTmpError reports why a spawned session's TMPDIR shape is
// wrong, or nil when it matches the shipped platform's contract: TMPDIR names an
// existing 1777 sticky <host-temp>/evener-<uid>/tmp/<name> directory distinct
// from the private scratch.
func processRuntimeSessionTmpError(name, tmpDir, scratch string) error {
	if tmpDir == "" || tmpDir == scratch {
		return fmt.Errorf("%s TMPDIR = %q, want a world-usable temp directory distinct from the private scratch %q",
			name, tmpDir, scratch)
	}
	tree := filepath.Dir(tmpDir)
	if filepath.Base(tree) != "tmp" || filepath.Base(filepath.Dir(tree)) != userDirNameForTest() {
		return fmt.Errorf("%s TMPDIR = %q, want <host-temp>/%s/tmp/<name>", name, tmpDir, userDirNameForTest())
	}
	info, err := os.Stat(tmpDir)
	if err != nil {
		return fmt.Errorf("%s TMPDIR %q: %w", name, tmpDir, err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o777 || info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("%s TMPDIR %q mode = %v, want an existing 1777 sticky directory", name, tmpDir, info.Mode())
	}
	return nil
}

// TestProcessRuntimeSessionTmpError exercises processRuntimeSessionTmpError
// directly. Only the accepting case needs a real sticky directory, which a
// platform that never reports os.ModeSticky cannot supply; every rejection arm
// is platform independent and runs everywhere.
func TestProcessRuntimeSessionTmpError(t *testing.T) {
	t.Parallel()
	scratch := t.TempDir()
	shaped := sessionTmpDirForTest(t, userDirNameForTest(), "tmp", 0o777|os.ModeSticky)
	wrongTree := sessionTmpDirForTest(t, userDirNameForTest(), "not-tmp", 0o777|os.ModeSticky)
	wrongUserDir := sessionTmpDirForTest(t, "plain-dir", "tmp", 0o777|os.ModeSticky)
	wrongMode := sessionTmpDirForTest(t, userDirNameForTest(), "tmp", 0o755)
	nonDir := sessionTmpFileForTest(t)

	cases := []struct {
		name        string
		tmpDir      string
		scratch     string
		needsSticky bool
		wantErr     bool
	}{
		{"accepts temp directory", shaped, scratch, true, false},
		{"rejects scratch", scratch, scratch, false, true},
		{"rejects empty", "", scratch, false, true},
		{"rejects wrong tree", wrongTree, scratch, false, true},
		{"rejects wrong per-user directory", wrongUserDir, scratch, false, true},
		{"rejects non-world mode", wrongMode, scratch, false, true},
		{"rejects non-directory", nonDir, scratch, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needsSticky && !sandbox.SessionTmpSupported {
				t.Skip("this platform never reports os.ModeSticky, so it cannot mint the directory this case accepts")
			}
			err := processRuntimeSessionTmpError("env", tc.tmpDir, tc.scratch)
			if (err != nil) != tc.wantErr {
				t.Fatalf("processRuntimeSessionTmpError(%q, %q) = %v, wantErr=%t",
					tc.tmpDir, tc.scratch, err, tc.wantErr)
			}
		})
	}
}

// userDirNameForTest is the name of this user's directory in a temp base.
func userDirNameForTest() string {
	return filepath.Base(sandbox.UserTempDir(""))
}

// sessionTmpDirForTest mints <fresh base>/userDir/tree/S1 in mode perm, so the
// predicate's rejection arms can be given a directory of any shape.
func sessionTmpDirForTest(t *testing.T, userDir, tree string, perm os.FileMode) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), userDir, tree, "S1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, perm); err != nil {
		t.Fatal(err)
	}
	return dir
}

// sessionTmpFileForTest mints a non-directory where a temp directory would be,
// so the predicate's IsDir rejection arm is exercised.
func sessionTmpFileForTest(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), userDirNameForTest(), "tmp", "S1")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
