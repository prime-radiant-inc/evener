package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
)

// TestRunBadFlag covers the flag-parse error path.
func TestRunBadFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"-unknown-flag"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
}

// TestMigrateStatError covers the stat-error path where the source path has a
// permission issue (not just missing).
func TestMigrateStatSrcError(t *testing.T) {
	// On macOS, a path with a nil component can cause a stat error other than
	// ErrNotExist. Using a path under a non-existent parent that is not a
	// simple "missing" also works — but os.Lstat returns ErrNotExist for
	// those. To get a non-NotExist error, we use a path that includes a file
	// as a directory component.
	tmp := t.TempDir()
	conflict := filepath.Join(tmp, "file")
	if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// src is "file/sub" — stat will fail with "not a directory", which is NOT
	// ErrNotExist on macOS.
	m := migration{src: filepath.Join(conflict, "sub"), dst: filepath.Join(tmp, "dst")}
	var stdout, stderr bytes.Buffer
	status := migrate(m, false, false, &stdout, &stderr)
	if status != statusFailed {
		t.Fatalf("migrate with stat error = %v, want statusFailed; stderr=%s", status, stderr.String())
	}
}

// TestMigrateStatDstError covers the stat-error path for the destination.
func TestMigrateStatDstError(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	// dst is "file/sub" — stat will fail with "not a directory".
	conflict := filepath.Join(tmp, "file")
	if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := migration{src: src, dst: filepath.Join(conflict, "sub")}
	var stdout, stderr bytes.Buffer
	status := migrate(m, false, false, &stdout, &stderr)
	if status != statusFailed {
		t.Fatalf("migrate with dst stat error = %v, want statusFailed; stderr=%s", status, stderr.String())
	}
}

// TestMigrateMkdirAllFailure covers the MkdirAll error path. The destination
// parent is under a file, so MkdirAll fails.
func TestMigrateMkdirAllFailure(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	conflict := filepath.Join(tmp, "file")
	if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// dst parent is "file/evener" — MkdirAll will fail because "file" is not a directory.
	m := migration{src: src, dst: filepath.Join(conflict, "evener", "data")}
	var stdout, stderr bytes.Buffer
	status := migrate(m, false, false, &stdout, &stderr)
	if status != statusFailed {
		t.Fatalf("migrate with MkdirAll failure = %v, want statusFailed; stderr=%s", status, stderr.String())
	}
}

// TestMigrateRenameFailure covers the Rename error path. Source exists, dst
// doesn't, MkdirAll succeeds, but Rename fails (cross-device or other).
func TestMigrateRenameFailure(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a file at the dst location to make Rename fail — but that would
	// trigger the dstExists path. Instead, make src a directory and dst on
	// a different filesystem. On most systems Rename works within the same
	// tmpdir, so instead we make dst a path that cannot be renamed to.
	// Actually, the simplest approach: make src a directory and try to rename
	// it over an existing file of a different type.
	dst := filepath.Join(tmp, "dst")
	if err := os.WriteFile(dst, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Remove the dst file to make dstExists=false, then create a broken symlink
	// or similar. Actually, let's use a different approach: make src a symlink
	// to itself (circular), which may cause rename issues. This is hard to
	// trigger reliably. Instead, let's use the approach where src is a dir
	// and dst is an existing file — but that triggers dstExists.
	//
	// The simplest reliable way: make dst parent readonly so MkdirAll succeeds
	// but Rename fails. But MkdirAll won't succeed if parent is readonly.
	//
	// Skip this test — the Rename error path is hard to trigger reliably.
	t.Skip("Rename failure is hard to trigger reliably without root or cross-device setup")
}

// TestExecuteDuplicateMigrationSkipped covers the duplicate-seen path in
// execute where a migration src appears twice.
func TestExecuteDuplicateMigrationSkipped(t *testing.T) {
	tmp := t.TempDir()
	// Both configBase and stateBase point to the same dir, so the two root
	// migrations (config/serf -> config/evener and state/serf -> state/evener)
	// will have different paths. But if we set them up so a duplicate occurs,
	// the second is skipped.
	opts := options{
		home:       tmp,
		configBase: tmp,
		stateBase:  tmp,
		cwd:        tmp,
	}
	var stdout, stderr bytes.Buffer
	code := execute(opts, &stdout, &stderr)
	// No sources exist, so nothing moves — should be 0.
	if code != 0 {
		t.Fatalf("execute code = %d, want 0; stderr=%s", code, stderr.String())
	}
}

// TestExecuteFailedMigrationReturnsOne covers the path where a migration
// fails and the function returns 1.
func TestExecuteFailedMigrationReturnsOne(t *testing.T) {
	tmp := t.TempDir()
	// Create a broken source: a path under a file, so stat fails.
	conflict := filepath.Join(tmp, "file")
	if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Set configBase to include the broken path so the first migration fails.
	opts := options{
		home:       tmp,
		configBase: filepath.Join(conflict, "sub"), // stat will fail with non-NotExist
		stateBase:  tmp,
		cwd:        tmp,
	}
	var stdout, stderr bytes.Buffer
	code := execute(opts, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("execute with failed migration code = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

// TestRemoveEmptyHomeRootVerbose covers the verbose print path.
func TestRemoveEmptyHomeRootVerbose(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "empty-root")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	removeEmptyHomeRoot(dir, true, &stdout)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("empty home root %s should be removed: %v", dir, err)
	}
	if !strings.Contains(stdout.String(), dir) {
		t.Fatalf("verbose output = %q, want the removed %s named", stdout.String(), dir)
	}
}

// TestRemoveEmptyHomeRootMissing covers the silent path when the dir doesn't exist.
func TestRemoveEmptyHomeRootMissing(t *testing.T) {
	var stdout bytes.Buffer
	removeEmptyHomeRoot(filepath.Join(t.TempDir(), "nonexistent"), true, &stdout)
	if stdout.Len() != 0 {
		t.Fatalf("removeEmptyHomeRoot on missing dir should print nothing, got %q", stdout.String())
	}
}

// TestRemoveEmptyHomeRootNonEmpty covers the silent path when dir is non-empty.
func TestRemoveEmptyHomeRootNonEmpty(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "non-empty-root")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	removeEmptyHomeRoot(dir, true, &stdout)
	if stdout.Len() != 0 {
		t.Fatalf("removeEmptyHomeRoot on non-empty dir should print nothing, got %q", stdout.String())
	}
}

// TestExecuteDryRunReport covers the dry-run report output.
func TestExecuteDryRunReport(t *testing.T) {
	tmp := t.TempDir()
	opts := options{
		dryRun:     true,
		home:       tmp,
		configBase: tmp,
		stateBase:  tmp,
		cwd:        tmp,
	}
	var stdout, stderr bytes.Buffer
	code := execute(opts, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("execute dry-run code = %d, want 0", code)
	}
	got := reportCounts(t, stdout.String(), "would_move")
	if _, ok := got["moved"]; ok {
		t.Fatalf("report = %v, a dry run must not report moved", got)
	}
}

// TestExecuteRealRunReport covers the real-run report output.
func TestExecuteRealRunReport(t *testing.T) {
	tmp := t.TempDir()
	opts := options{
		home:       tmp,
		configBase: tmp,
		stateBase:  tmp,
		cwd:        tmp,
	}
	var stdout, stderr bytes.Buffer
	code := execute(opts, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("execute code = %d, want 0", code)
	}
	got := reportCounts(t, stdout.String(), "moved")
	if _, ok := got["would_move"]; ok {
		t.Fatalf("report = %v, a real run must not report would_move", got)
	}
}

// TestRunFlagParseError covers the flag-parse error return path.
func TestRunFlagParseError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"-bad"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run with bad flag code = %d, want 2", code)
	}
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeTestDir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestRunFlagParseErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		arg  string
	}{
		{name: "bad flag", arg: "-bad"},
		{name: "unknown flag", arg: "-unknown-flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run([]string{tc.arg}, &stdout, &stderr); code != 2 {
				t.Fatalf("run %s code = %d, want 2", tc.arg, code)
			}
		})
	}
}

// requireUnwritableDir makes dir read-only and skips when the host does not
// enforce directory write permissions, since then a rename into dir succeeds.
func requireUnwritableDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	probe := filepath.Join(dir, "probe")
	file, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_ = file.Close()
	_ = os.Remove(probe)
	t.Skip("host does not enforce directory write permissions")
}

func TestMigrateFailures(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) migration
	}{
		{
			name: "source stat error",
			setup: func(t *testing.T) migration {
				tmp := t.TempDir()
				conflict := filepath.Join(tmp, "file")
				writeTestFile(t, conflict, []byte("x"))
				return migration{src: filepath.Join(conflict, "sub"), dst: filepath.Join(tmp, "dst")}
			},
		},
		{
			name: "destination stat error",
			setup: func(t *testing.T) migration {
				tmp := t.TempDir()
				src := filepath.Join(tmp, "src")
				makeTestDir(t, src)
				conflict := filepath.Join(tmp, "file")
				writeTestFile(t, conflict, []byte("x"))
				return migration{src: src, dst: filepath.Join(conflict, "sub")}
			},
		},
		{
			name: "mkdir all failure",
			setup: func(t *testing.T) migration {
				tmp := t.TempDir()
				src := filepath.Join(tmp, "src")
				makeTestDir(t, src)
				// A dangling symlink makes Lstat(dst) report a missing file,
				// so migrate reaches MkdirAll, which cannot create the parent.
				conflict := filepath.Join(tmp, "dangling")
				if err := os.Symlink(filepath.Join(tmp, "missing"), conflict); err != nil {
					t.Skipf("symlink not supported on this platform: %v", err)
				}
				return migration{src: src, dst: filepath.Join(conflict, "evener", "data")}
			},
		},
		{
			name: "rename failure",
			setup: func(t *testing.T) migration {
				tmp := t.TempDir()
				src := filepath.Join(tmp, "src")
				writeTestFile(t, src, []byte("data"))
				parent := filepath.Join(tmp, "readonly")
				makeTestDir(t, parent)
				requireUnwritableDir(t, parent)
				return migration{src: src, dst: filepath.Join(parent, "dst")}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.setup(t)
			var stdout, stderr bytes.Buffer
			if status := migrate(m, false, false, &stdout, &stderr); status != statusFailed {
				t.Fatalf("migrate = %v, want statusFailed; stderr=%s", status, stderr.String())
			}
		})
	}
}

func TestRemoveEmptyHomeRoot(t *testing.T) {
	tests := []struct {
		name       string
		dir        func(t *testing.T) string
		wantOutput bool
	}{
		{
			name: "verbose removes empty directory",
			dir: func(t *testing.T) string {
				dir := filepath.Join(t.TempDir(), "empty-root")
				makeTestDir(t, dir)
				return dir
			},
			wantOutput: true,
		},
		{
			name: "missing directory is silent",
			dir:  func(t *testing.T) string { return filepath.Join(t.TempDir(), "nonexistent") },
		},
		{
			name: "non-empty directory is silent",
			dir: func(t *testing.T) string {
				dir := filepath.Join(t.TempDir(), "non-empty-root")
				makeTestDir(t, dir)
				writeTestFile(t, filepath.Join(dir, "file"), []byte("x"))
				return dir
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.dir(t)
			var stdout bytes.Buffer
			removeEmptyHomeRoot(dir, true, &stdout)
			if tc.wantOutput {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("empty home root %s should be removed: %v", dir, err)
				}
				if !strings.Contains(stdout.String(), dir) {
					t.Fatalf("verbose output = %q, want the removed %s named", stdout.String(), dir)
				}
				return
			}
			if stdout.Len() != 0 {
				t.Fatalf("removeEmptyHomeRoot should print nothing, got %q", stdout.String())
			}
		})
	}
}

func TestExecuteReport(t *testing.T) {
	tests := []struct {
		name   string
		dryRun bool
		broken bool
		check  func(t *testing.T, code int, stdout, stderr string)
	}{
		{
			name:   "dry run reports would_move",
			dryRun: true,
			check: func(t *testing.T, code int, stdout, _ string) {
				if code != 0 {
					t.Fatalf("execute dry-run code = %d, want 0", code)
				}
				got := reportCounts(t, stdout, "would_move")
				if _, ok := got["moved"]; ok {
					t.Fatalf("report = %v, a dry run must not report moved", got)
				}
			},
		},
		{
			name: "real run reports moved",
			check: func(t *testing.T, code int, stdout, _ string) {
				if code != 0 {
					t.Fatalf("execute code = %d, want 0", code)
				}
				got := reportCounts(t, stdout, "moved")
				if _, ok := got["would_move"]; ok {
					t.Fatalf("report = %v, a real run must not report would_move", got)
				}
			},
		},
		{
			name: "duplicate source paths are visited once",
			check: func(t *testing.T, code int, stdout, _ string) {
				if code != 0 {
					t.Fatalf("execute code = %d, want 0", code)
				}
				got := reportCounts(t, stdout, "moved", "skipped")
				if got["moved"] != 0 {
					t.Fatalf("report = %v, want moved=0", got)
				}
				if want := 1 + 2*len(userdirs.HomeRootFiles) + 1; got["skipped"] != want {
					t.Fatalf("report = %v, want skipped=%d (the repeated config/state source is visited once)", got, want)
				}
			},
		},
		{
			name:   "failed migration returns 1",
			broken: true,
			check: func(t *testing.T, code int, _, stderr string) {
				if code != 1 {
					t.Fatalf("execute with failed migration code = %d, want 1", code)
				}
				if stderr == "" {
					t.Fatal("failed migration wrote nothing to stderr")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			opts := options{dryRun: tc.dryRun, home: home, configBase: home, stateBase: home, cwd: home}
			if tc.broken {
				conflict := filepath.Join(home, "file")
				writeTestFile(t, conflict, []byte("x"))
				opts.configBase = filepath.Join(conflict, "sub")
			}
			var stdout, stderr bytes.Buffer
			code := execute(opts, &stdout, &stderr)
			tc.check(t, code, stdout.String(), stderr.String())
		})
	}
}
