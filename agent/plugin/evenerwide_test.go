package plugin

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/testperm"
)

// freshXDGCommandsDir points XDG_CONFIG_HOME at a fresh temp directory and
// returns the user-global commands directory inside it.
func freshXDGCommandsDir(t *testing.T) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	return filepath.Join(xdg, "evener", "commands")
}

type evenerWideWant struct{ source, body string }

type evenerWideScan struct {
	files map[string]string
	want  map[string]evenerWideWant
}

type evenerWideProject struct {
	gitRoot bool
	cwd     string
	files   map[string]string
}

type evenerWideCase struct {
	name           string
	noUserSkills   bool
	emptyWorkdir   bool
	project        *evenerWideProject
	scans          []evenerWideScan
	wantWarnings   int
	wantWarningDir bool
	wantCompatCode bool
	wantEmptyCode  bool
}

func singleEvenerWideScan(files map[string]string, want map[string]evenerWideWant) []evenerWideScan {
	return []evenerWideScan{{files: files, want: want}}
}

func TestDiscoverEvenerWideCommands(t *testing.T) {
	for _, tc := range []evenerWideCase{
		{
			name:  "user_global_only",
			scans: singleEvenerWideScan(map[string]string{"review.md": "global body"}, map[string]evenerWideWant{"review": {"user", "global body"}}),
		},
		{
			name:    "project_shadows_user",
			scans:   singleEvenerWideScan(map[string]string{"review.md": "global body"}, map[string]evenerWideWant{"review": {"project", "project body"}}),
			project: &evenerWideProject{files: map[string]string{".evener/commands/review.md": "project body"}},
		},
		{
			name: "project_git_root_to_cwd_ordering",
			scans: singleEvenerWideScan(map[string]string{"review.md": "global body"}, map[string]evenerWideWant{
				"review":    {"project", "cwd body"},
				"root-only": {"project", "root-only body"},
			}),
			project: &evenerWideProject{gitRoot: true, cwd: "one/two", files: map[string]string{
				".evener/commands/review.md":         "root body",
				".evener/commands/root-only.md":      "root-only body",
				"one/.evener/commands/review.md":     "one body",
				"one/two/.evener/commands/review.md": "cwd body",
			}},
		},
		{
			name:         "empty_working_directory_still_scans_user",
			emptyWorkdir: true,
			scans:        singleEvenerWideScan(map[string]string{"review.md": "global body"}, map[string]evenerWideWant{"review": {"user", "global body"}}),
		},
		{
			name:  "ignores_non_markdown",
			scans: singleEvenerWideScan(map[string]string{"review.md": "body", "notes.txt": "x"}, map[string]evenerWideWant{"review": {"user", "body"}}),
		},
		{
			name: "isolated_xdg_config_home",
			scans: []evenerWideScan{
				{files: map[string]string{"first.md": "first body"}, want: map[string]evenerWideWant{"first": {"user", "first body"}}},
				{files: map[string]string{"second.md": "second body"}, want: map[string]evenerWideWant{"second": {"user", "second body"}}},
			},
		},
		{
			// EVENER_NO_USER_SKILLS pins #3487: the tool-fluency harness sets
			// EVENER_NO_USER_SKILLS so an eval round depends only on the
			// revision under test, and the operator's user-global commands are
			// one source that must not reach it. Project commands stay, so a
			// probe still sees the commands its own fixture declares.
			name:         "hides_user_global_when_no_user_skills",
			noUserSkills: true,
			scans:        singleEvenerWideScan(map[string]string{"operator-cmd.md": "operator body"}, map[string]evenerWideWant{"project-cmd": {"project", "project body"}}),
			project:      &evenerWideProject{files: map[string]string{".evener/commands/project-cmd.md": "project body"}},
		},
		{
			name: "rejects_bad_names",
			scans: singleEvenerWideScan(map[string]string{
				"ok.md":         "body",
				"p:forge.md":    "body", // colon: namespace forgery
				"my command.md": "body", // whitespace: uninvokable
				".md":           "body", // file named exactly ".md"
			}, map[string]evenerWideWant{"ok": {"user", "body"}}),
			wantWarnings: 3,
		},
		{
			name:          "malformed_frontmatter_skipped",
			scans:         singleEvenerWideScan(map[string]string{"broken.md": "---\n[unclosed\n---\nbody"}, nil),
			wantWarnings:  1,
			wantEmptyCode: true,
		},
		{
			name: "unenforced_frontmatter_is_compatibility_advisory",
			scans: singleEvenerWideScan(
				map[string]string{"front.md": "---\nmodel: gpt-5.2\nallowed-tools:\n  - shell\n---\nbody"},
				map[string]evenerWideWant{"front": {"user", "body"}},
			),
			wantWarnings:   1,
			wantCompatCode: true,
		},
		{
			name: "advisories",
			scans: singleEvenerWideScan(map[string]string{
				"exec.md":  "run !`git status` here",
				"front.md": "---\nmodel: gpt-5.2\nallowed-tools:\n  - shell\n---\nbody",
			}, map[string]evenerWideWant{
				"exec":  {"user", "run !`git status` here"},
				"front": {"user", "body"},
			}),
			wantWarnings:   2,
			wantWarningDir: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noUserSkills {
				t.Setenv(envvars.EVENERNoUserSkills.Name, "1")
			}
			var env execenv.ExecutionEnvironment
			if tc.emptyWorkdir {
				env = execenv.NewLocalExecutionEnvironment("")
			}
			if tc.project != nil {
				root := t.TempDir()
				loadFixtureFiles(t, root, tc.project.files)
				if tc.project.gitRoot {
					mustMkdirAll(t, filepath.Join(root, ".git"))
				}
				cwd := root
				if tc.project.cwd != "" {
					cwd = filepath.Join(root, tc.project.cwd)
				}
				env = execenv.NewLocalExecutionEnvironment(cwd)
			}
			for _, scan := range tc.scans {
				userDir := freshXDGCommandsDir(t)
				loadFixtureFiles(t, userDir, scan.files)
				got, warnings := DiscoverEvenerWideCommands(env)
				checkEvenerwideWarnings(t, warnings, userDir, tc)
				gotWants := make(map[string]evenerWideWant, len(got))
				for name, cmd := range got {
					gotWants[name] = evenerWideWant{source: cmd.Source, body: cmd.Body}
				}
				if !maps.Equal(gotWants, scan.want) {
					t.Errorf("commands = %v, want %v", gotWants, scan.want)
				}
			}
		})
	}
}

func checkEvenerwideWarnings(t *testing.T, warnings []events.WarningData, userDir string, tc evenerWideCase) {
	t.Helper()
	if len(warnings) != tc.wantWarnings {
		t.Fatalf("warnings = %v, want %d", warnings, tc.wantWarnings)
	}
	if tc.wantEmptyCode && warnings[0].Code != "" {
		t.Errorf("malformed warning code = %q, want empty", warnings[0].Code)
	}
	for _, w := range warnings {
		if tc.wantWarningDir && !strings.Contains(w.Message, userDir) {
			t.Errorf("warning %q does not name the file under %s", w.Message, userDir)
		}
	}
	if tc.wantCompatCode && warnings[0].Code != events.WarningCodePluginCompatibility {
		t.Errorf("warning code = %q, want %q", warnings[0].Code, events.WarningCodePluginCompatibility)
	}
}

func TestScanEvenerwideDir_Unreadable(t *testing.T) {
	for _, unreadableDir := range []bool{true, false} {
		name := "unreadable_file"
		if unreadableDir {
			name = "unreadable_dir"
		}
		t.Run(name, func(t *testing.T) {
			testperm.RequireUnreadablePathEnforced(t)
			dir := t.TempDir()
			scanDir := dir
			target := filepath.Join(dir, "secret.md")
			restoreMode := os.FileMode(0o644)
			if unreadableDir {
				scanDir = filepath.Join(dir, "unreadable")
				mustMkdirAll(t, scanDir)
				target = filepath.Join(scanDir, "x.md")
				restoreMode = 0o755
			}
			if err := os.WriteFile(target, []byte("body"), 0o644); err != nil {
				t.Fatal(err)
			}
			chmodPath := target
			if unreadableDir {
				chmodPath = scanDir
			}
			if err := os.Chmod(chmodPath, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(chmodPath, restoreMode) })

			out := map[string]Command{}
			var warnings []events.WarningData
			scanEvenerwideDir(scanDir, "user", out, &warnings)
			if len(warnings) == 0 {
				t.Errorf("expected %s warning, got none", name)
			}
		})
	}
}

func TestDiscoverEvenerWideCommands_HomeFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	loadFixtureFiles(t, filepath.Join(home, ".config", "evener", "commands"), map[string]string{
		"home.md": "home body",
	})
	got, warnings := DiscoverEvenerWideCommands(nil)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	cmd, ok := got["home"]
	if !ok || cmd.Source != "user" || cmd.Body != "home body" {
		t.Fatalf("commands = %+v, want user command 'home' with body 'home body'", got)
	}

	orig := evenerwideUserHomeDir
	t.Cleanup(func() { evenerwideUserHomeDir = orig })
	evenerwideUserHomeDir = func() (string, error) { return "", os.ErrNotExist }
	if dir := globalCommandsDir(); dir != "" {
		t.Fatalf("globalCommandsDir() with UserHomeDir error = %q, want empty", dir)
	}
}
