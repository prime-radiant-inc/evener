package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars"
)

// TestRunXDGDefaults covers the XDG default path computation (lines 127-128,
// 132-133) when XDG env vars are unset.
func TestRunXDGDefaults(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv(envvars.XDGConfigHome.Name, "")
	t.Setenv(envvars.XDGStateHome.Name, "")
	// run scans the working directory and its ancestor git roots for project
	// .serf directories; without this a developer's checkout would be migrated.
	t.Chdir(tmp)

	var stdout, stderr bytes.Buffer
	code := run(nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%s", code, stderr.String())
	}
	if got := reportCounts(t, stdout.String(), "moved", "failed"); got["moved"] != 0 || got["failed"] != 0 {
		t.Fatalf("report = %v, want a real-run report with nothing moved or failed", got)
	}
}

// TestDiscoverProjectMigrationsWithGitRoot covers the git-root discovery path
// (lines 382-384) in discoverProjectMigrations.
func TestDiscoverProjectMigrationsWithGitRoot(t *testing.T) {
	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, "project", ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(tmp, "project", "subdir")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	migrations := discoverProjectMigrations(cwd)
	if len(migrations) < 2 {
		t.Fatalf("discoverProjectMigrations = %d migrations, want >= 2 (cwd + git root)", len(migrations))
	}
	// The first migration is always cwd.
	if migrations[0].src != filepath.Join(cwd, ".serf") {
		t.Fatalf("first migration src = %q, want %q", migrations[0].src, filepath.Join(cwd, ".serf"))
	}
	// One of the migrations should be the git root.
	foundGit := false
	for _, m := range migrations {
		if m.src == filepath.Join(tmp, "project", ".serf") {
			foundGit = true
			break
		}
	}
	if !foundGit {
		t.Fatalf("did not find git root migration among %v", migrations)
	}
}

// TestDiscoverProjectMigrationsDuplicateGitRoot covers the duplicate-seen
// path (lines 367-369) where cwd is itself a git root.
func TestDiscoverProjectMigrationsDuplicateGitRoot(t *testing.T) {
	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	migrations := discoverProjectMigrations(tmp)
	// cwd is also a git root, so the git-root add() is a duplicate.
	if len(migrations) != 1 {
		t.Fatalf("discoverProjectMigrations with cwd==git root = %d migrations, want 1 (deduped)", len(migrations))
	}
}

// TestRepairHomeRootFileReferences covers the repairHomeRootFileReferences
// function with an actual migrated tree.
func TestRepairHomeRootFileReferences(t *testing.T) {
	tmp := t.TempDir()
	// Create a config root with a file that references an old path.
	configRoot := filepath.Join(tmp, "config", "evener")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(tmp, "home", ".serf", "providers.toml")
	newPath := filepath.Join(configRoot, "providers.toml")
	body := `# config referencing ` + oldPath + `\n`
	if err := os.WriteFile(filepath.Join(configRoot, "hub.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := options{
		home:       filepath.Join(tmp, "home"),
		configBase: filepath.Join(tmp, "config"),
		stateBase:  filepath.Join(tmp, "state"),
	}
	var stdout, stderr bytes.Buffer
	repairHomeRootFileReferences(opts, &stdout, &stderr)
	// The file should be rewritten.
	got, err := os.ReadFile(filepath.Join(configRoot, "hub.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), oldPath) {
		t.Fatalf("old path still present in hub.toml: %s", got)
	}
	if !strings.Contains(string(got), newPath) {
		t.Fatalf("new path not in hub.toml: %s", got)
	}
}

// TestExecuteWithMoveAndRepair covers the full execute path including
// move and repair, exercising lines 313-318 and 327-328.
func TestExecuteWithMoveAndRepair(t *testing.T) {
	tmp := t.TempDir()
	// Create a legacy .serf directory with a providers.toml.
	home := filepath.Join(tmp, "home")
	serfDir := filepath.Join(home, ".serf")
	if err := os.MkdirAll(serfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write providers.toml that references its own old path.
	oldPath := filepath.Join(serfDir, "providers.toml")
	body := `# old path: ` + oldPath + `\n`
	if err := os.WriteFile(oldPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := options{
		home:       home,
		configBase: filepath.Join(tmp, "config"),
		stateBase:  filepath.Join(tmp, "state"),
		cwd:        tmp,
	}
	var stdout, stderr bytes.Buffer
	code := execute(opts, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("execute code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	// The file should have been moved.
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old path should not exist after migration")
	}
	newFile := filepath.Join(tmp, "config", "evener", "providers.toml")
	got, err := os.ReadFile(newFile)
	if err != nil {
		t.Fatalf("read migrated file: %v", err)
	}
	if strings.Contains(string(got), oldPath) {
		t.Fatalf("old path should have been rewritten in migrated file: %s", got)
	}
}

func TestRunModeCases(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "uses XDG defaults",
			run: func(t *testing.T) {
				tmp := t.TempDir()
				t.Setenv("HOME", tmp)
				t.Setenv(envvars.XDGConfigHome.Name, "")
				t.Setenv(envvars.XDGStateHome.Name, "")
				// run scans the working directory and its ancestor git roots for project
				// .serf directories; without this a developer's checkout would be migrated.
				t.Chdir(tmp)

				var stdout, stderr bytes.Buffer
				code := run(nil, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("code = %d, want 0; stderr=%s", code, stderr.String())
				}
				if got := reportCounts(t, stdout.String(), "moved", "failed"); got["moved"] != 0 || got["failed"] != 0 {
					t.Fatalf("report = %v, want a real-run report with nothing moved or failed", got)
				}
			},
		},
		{
			name: "respects XDG environment variables",
			run: func(t *testing.T) {
				home := t.TempDir()
				configHome := filepath.Join(home, "custom-config")
				stateHome := filepath.Join(home, "custom-state")

				configSrc := filepath.Join(configHome, "serf")
				if err := os.MkdirAll(filepath.Join(configSrc, "skills"), 0o755); err != nil {
					t.Fatalf("mkdir config source: %v", err)
				}
				stateSrc := filepath.Join(stateHome, "serf")
				if err := os.MkdirAll(filepath.Join(stateSrc, "projects"), 0o755); err != nil {
					t.Fatalf("mkdir state source: %v", err)
				}

				t.Setenv("HOME", home)
				t.Setenv("XDG_CONFIG_HOME", configHome)
				t.Setenv("XDG_STATE_HOME", stateHome)

				// Isolate cwd to a temp dir to prevent the project scan from finding
				// unrelated .evener directories in ancestor git roots.
				t.Chdir(t.TempDir())

				var stdout, stderr bytes.Buffer
				code := run(nil, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("code = %d, want 0; stderr = %q", code, stderr.String())
				}

				if _, err := os.Stat(configSrc); !os.IsNotExist(err) {
					t.Fatalf("config source %s should be gone", configSrc)
				}
				if _, err := os.Stat(filepath.Join(configHome, "evener", "skills")); err != nil {
					t.Fatalf("config skills not in dest: %v", err)
				}
				if _, err := os.Stat(stateSrc); !os.IsNotExist(err) {
					t.Fatalf("state source %s should be gone", stateSrc)
				}
				if _, err := os.Stat(filepath.Join(stateHome, "evener", "projects")); err != nil {
					t.Fatalf("state projects not in dest: %v", err)
				}
			},
		},
		{
			name: "rejects positional arguments",
			run: func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv(envvars.XDGConfigHome.Name, "")
				t.Setenv(envvars.XDGStateHome.Name, "")
				t.Chdir(t.TempDir())
				legacy := filepath.Join(home, ".serf", "providers.toml")
				if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(legacy, []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}

				var stdout, stderr bytes.Buffer
				code := run([]string{"unexpected"}, &stdout, &stderr)
				if code != 2 {
					t.Fatalf("code = %d, want 2; stderr = %q", code, stderr.String())
				}
				if stderr.Len() == 0 {
					t.Fatal("refusal wrote nothing to stderr")
				}
				if stdout.Len() != 0 {
					t.Fatalf("refusal printed a report: %q", stdout.String())
				}
				if _, err := os.Stat(legacy); err != nil {
					t.Fatalf("refused run must not move %s: %v", legacy, err)
				}
			},
		},
		{
			name: "ignores relative XDG config home",
			run: func(t *testing.T) {
				home := t.TempDir()
				cwd := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv(envvars.XDGConfigHome.Name, "relative-config")
				t.Setenv(envvars.XDGStateHome.Name, "")
				t.Chdir(cwd)

				cwdLegacy := filepath.Join(cwd, "relative-config", "serf", "skills")
				homeLegacy := filepath.Join(home, ".config", "serf", "skills")
				for _, dir := range []string{cwdLegacy, homeLegacy} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}

				var stdout, stderr bytes.Buffer
				if code := run(nil, &stdout, &stderr); code != 0 {
					t.Fatalf("code = %d, want 0; stderr = %q", code, stderr.String())
				}
				if _, err := os.Stat(filepath.Join(home, ".config", "evener", "skills")); err != nil {
					t.Fatalf("home config root not migrated: %v", err)
				}
				if _, err := os.Stat(cwdLegacy); err != nil {
					t.Fatalf("legacy config under the working directory was touched: %v", err)
				}
				if _, err := os.Stat(filepath.Join(cwd, "relative-config", "evener")); !os.IsNotExist(err) {
					t.Fatalf("migrate wrote a config root under the working directory: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestDiscoverProjectMigrationsTable(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "cwd and git root",
			run: func(t *testing.T) {
				tmp := t.TempDir()
				makeTestDir(t, filepath.Join(tmp, "project", ".git"))
				cwd := filepath.Join(tmp, "project", "subdir")
				makeTestDir(t, cwd)
				migrations := discoverProjectMigrations(cwd)
				if len(migrations) < 2 {
					t.Fatalf("discoverProjectMigrations = %d migrations, want >= 2 (cwd + git root)", len(migrations))
				}
				// The first migration is always cwd.
				if migrations[0].src != filepath.Join(cwd, ".serf") {
					t.Fatalf("first migration src = %q, want %q", migrations[0].src, filepath.Join(cwd, ".serf"))
				}
				// One of the migrations should be the git root.
				foundGit := false
				for _, m := range migrations {
					if m.src == filepath.Join(tmp, "project", ".serf") {
						foundGit = true
						break
					}
				}
				if !foundGit {
					t.Fatalf("did not find git root migration among %v", migrations)
				}
			},
		},
		{
			name: "duplicate cwd git root",
			run: func(t *testing.T) {
				tmp := t.TempDir()
				makeTestDir(t, filepath.Join(tmp, ".git"))
				migrations := discoverProjectMigrations(tmp)
				// cwd is also a git root, so the git-root add() is a duplicate.
				if len(migrations) != 1 {
					t.Fatalf("discoverProjectMigrations with cwd==git root = %d migrations, want 1 (deduped)", len(migrations))
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestExecuteMoveAndRepairTable(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "repair home root file references",
			run: func(t *testing.T) {
				tmp := t.TempDir()
				// Create a config root with a file that references an old path.
				configRoot := filepath.Join(tmp, "config", "evener")
				makeTestDir(t, configRoot)
				oldPath := filepath.Join(tmp, "home", ".serf", "providers.toml")
				newPath := filepath.Join(configRoot, "providers.toml")
				body := `# config referencing ` + oldPath + `\n`
				writeTestFile(t, filepath.Join(configRoot, "hub.toml"), []byte(body))
				opts := options{
					home:       filepath.Join(tmp, "home"),
					configBase: filepath.Join(tmp, "config"),
					stateBase:  filepath.Join(tmp, "state"),
				}
				var stdout, stderr bytes.Buffer
				repairHomeRootFileReferences(opts, &stdout, &stderr)
				// The file should be rewritten.
				got, err := os.ReadFile(filepath.Join(configRoot, "hub.toml"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(got), oldPath) {
					t.Fatalf("old path still present in hub.toml: %s", got)
				}
				if !strings.Contains(string(got), newPath) {
					t.Fatalf("new path not in hub.toml: %s", got)
				}
			},
		},
		{
			name: "execute moves and repairs",
			run: func(t *testing.T) {
				tmp := t.TempDir()
				// Create a legacy .serf directory with a providers.toml.
				home := filepath.Join(tmp, "home")
				serfDir := filepath.Join(home, ".serf")
				makeTestDir(t, serfDir)
				// Write providers.toml that references its own old path.
				oldPath := filepath.Join(serfDir, "providers.toml")
				body := `# old path: ` + oldPath + `\n`
				writeTestFile(t, oldPath, []byte(body))
				opts := options{
					home:       home,
					configBase: filepath.Join(tmp, "config"),
					stateBase:  filepath.Join(tmp, "state"),
					cwd:        tmp,
				}
				var stdout, stderr bytes.Buffer
				code := execute(opts, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("execute code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
				}
				// The file should have been moved.
				if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
					t.Fatalf("old path should not exist after migration")
				}
				newFile := filepath.Join(tmp, "config", "evener", "providers.toml")
				got, err := os.ReadFile(newFile)
				if err != nil {
					t.Fatalf("read migrated file: %v", err)
				}
				if strings.Contains(string(got), oldPath) {
					t.Fatalf("old path should have been rewritten in migrated file: %s", got)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}
