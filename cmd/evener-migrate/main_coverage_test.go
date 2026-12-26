package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
)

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
		chdir  bool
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
			name:  "duplicate source paths are visited once",
			chdir: true,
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
			if tc.chdir {
				t.Chdir(home)
				opts.cwd = "."
			}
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
