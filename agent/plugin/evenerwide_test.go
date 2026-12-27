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
)

// writeEvenerwideCommand writes dir/<name>.md with content and returns dir.
func writeEvenerwideCommand(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverEvenerWideCommands_UserGlobalOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	global := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "evener", "commands")
	writeEvenerwideCommand(t, global, "review", "global body")

	got, warnings := DiscoverEvenerWideCommands(nil) // nil env: no project walk
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	cmd, ok := got["review"]
	if !ok {
		t.Fatalf("no command %q; got keys %v", "review", maps.Keys(got))
	}
	if cmd.Source != "user" || cmd.Body != "global body" {
		t.Errorf("got %+v, want Source=user Body=%q", cmd, "global body")
	}
}

func TestDiscoverEvenerWideCommands_ProjectShadowsUser(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeEvenerwideCommand(t, filepath.Join(xdg, "evener", "commands"), "review", "global body")

	workDir := t.TempDir() // not a git repo: root == cwd
	writeEvenerwideCommand(t, filepath.Join(workDir, ".evener", "commands"), "review", "project body")

	env := execenv.NewLocalExecutionEnvironment(workDir)
	got, _ := DiscoverEvenerWideCommands(env)
	cmd := got["review"]
	if cmd.Source != "project" || cmd.Body != "project body" {
		t.Errorf("got %+v, want project command shadowing user-global", cmd)
	}
}

func TestDiscoverEvenerWideCommands_ProjectGitRootToCwdOrdering(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeEvenerwideCommand(t, filepath.Join(xdg, "evener", "commands"), "review", "global body")

	root := t.TempDir()
	cwd := filepath.Join(root, "one", "two")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	writeEvenerwideCommand(t, filepath.Join(root, ".evener", "commands"), "review", "root body")
	writeEvenerwideCommand(t, filepath.Join(root, "one", ".evener", "commands"), "review", "one body")
	writeEvenerwideCommand(t, filepath.Join(cwd, ".evener", "commands"), "review", "cwd body")
	writeEvenerwideCommand(t, filepath.Join(root, ".evener", "commands"), "root-only", "root-only body")

	got, warnings := DiscoverEvenerWideCommands(execenv.NewLocalExecutionEnvironment(cwd))
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if cmd := got["review"]; cmd.Source != "project" || cmd.Body != "cwd body" {
		t.Errorf("review = %+v, want deepest project command", cmd)
	}
	if cmd := got["root-only"]; cmd.Source != "project" || cmd.Body != "root-only body" {
		t.Errorf("root-only = %+v, want root project command", cmd)
	}
}

func TestDiscoverEvenerWideCommands_EmptyWorkingDirectoryStillScansUser(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	global := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "evener", "commands")
	writeEvenerwideCommand(t, global, "review", "global body")

	env := execenv.NewLocalExecutionEnvironment("")
	got, warnings := DiscoverEvenerWideCommands(env)
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if cmd := got["review"]; cmd.Source != "user" || cmd.Body != "global body" {
		t.Errorf("review = %+v, want user-global command", cmd)
	}
}

func TestDiscoverEvenerWideCommands_IgnoresNonMarkdown(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "evener", "commands")
	writeEvenerwideCommand(t, dir, "review", "body")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	got, warnings := DiscoverEvenerWideCommands(nil)
	if len(got) != 1 || len(warnings) != 0 {
		t.Errorf("got %d commands, %d warnings; want 1, 0", len(got), len(warnings))
	}
}

func TestDiscoverEvenerWideCommands_IsolatedXDGConfigHome(t *testing.T) {
	first := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", first)
	writeEvenerwideCommand(t, filepath.Join(first, "evener", "commands"), "first", "first body")
	got, warnings := DiscoverEvenerWideCommands(nil)
	if len(warnings) != 0 {
		t.Fatalf("first scan warnings = %v, want none", warnings)
	}
	if _, ok := got["first"]; !ok {
		t.Fatalf("first scan missing first command: %v", maps.Keys(got))
	}

	second := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", second)
	writeEvenerwideCommand(t, filepath.Join(second, "evener", "commands"), "second", "second body")
	got, warnings = DiscoverEvenerWideCommands(nil)
	if len(warnings) != 0 {
		t.Fatalf("second scan warnings = %v, want none", warnings)
	}
	if _, ok := got["second"]; !ok {
		t.Fatalf("second scan missing second command: %v", maps.Keys(got))
	}
	if _, ok := got["first"]; ok {
		t.Fatalf("second scan leaked first command: %v", maps.Keys(got))
	}
}

// TestDiscoverEvenerWideCommands_HidesUserGlobalWhenNoUserSkills pins #3487:
// the tool-fluency harness sets EVENER_NO_USER_SKILLS so an eval round depends
// only on the revision under test, and the operator's user-global commands are
// one source that must not reach it. Project commands stay, so a probe still
// sees the commands its own fixture declares.
func TestDiscoverEvenerWideCommands_HidesUserGlobalWhenNoUserSkills(t *testing.T) {
	t.Setenv(envvars.EVENERNoUserSkills.Name, "1")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeEvenerwideCommand(t, filepath.Join(xdg, "evener", "commands"), "operator-cmd", "operator body")

	workDir := t.TempDir()
	writeEvenerwideCommand(t, filepath.Join(workDir, ".evener", "commands"), "project-cmd", "project body")

	got, warnings := DiscoverEvenerWideCommands(execenv.NewLocalExecutionEnvironment(workDir))
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if _, ok := got["operator-cmd"]; ok {
		t.Errorf("operator user-global command reached a hermetic round: %v", maps.Keys(got))
	}
	if cmd, ok := got["project-cmd"]; !ok || cmd.Source != "project" {
		t.Errorf("project command must remain; got %+v", cmd)
	}
}

func TestDiscoverEvenerWideCommands_RejectsBadNames(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "evener", "commands")
	writeEvenerwideCommand(t, dir, "ok", "body")
	writeEvenerwideCommand(t, dir, "p:forge", "body")    // colon: namespace forgery
	writeEvenerwideCommand(t, dir, "my command", "body") // whitespace: uninvokable
	writeEvenerwideCommand(t, dir, "", "body")           // file named exactly ".md"

	got, warnings := DiscoverEvenerWideCommands(nil)
	if len(got) != 1 {
		t.Errorf("got keys %v, want only [ok]", maps.Keys(got))
	}
	if len(warnings) != 3 {
		t.Errorf("got %d warnings, want 3 (colon, whitespace, empty): %v", len(warnings), warnings)
	}
}

func TestDiscoverEvenerWideCommands_MalformedFrontmatterSkipped(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "evener", "commands")
	writeEvenerwideCommand(t, dir, "broken", "---\n[unclosed\n---\nbody")
	got, warnings := DiscoverEvenerWideCommands(nil)
	if len(got) != 0 || len(warnings) != 1 {
		t.Errorf("got %d commands, %d warnings; want 0, 1", len(got), len(warnings))
	}
	if len(warnings) == 1 && warnings[0].Code != "" {
		t.Errorf("malformed warning code = %q, want empty", warnings[0].Code)
	}
}

func TestDiscoverEvenerWideCommands_UnenforcedFrontmatterIsCompatibilityAdvisory(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "evener", "commands")
	writeEvenerwideCommand(t, dir, "front", "---\nmodel: gpt-5.2\nallowed-tools:\n  - shell\n---\nbody")

	_, warnings := DiscoverEvenerWideCommands(nil)
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want 1: %v", len(warnings), warnings)
	}
	if got := warnings[0].Code; got != events.WarningCodePluginCompatibility {
		t.Errorf("warning code = %q, want %q", got, events.WarningCodePluginCompatibility)
	}
}

func TestDiscoverEvenerWideCommands_Advisories(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "evener", "commands")
	writeEvenerwideCommand(t, dir, "exec", "run !`git status` here")
	writeEvenerwideCommand(t, dir, "front", "---\nmodel: gpt-5.2\nallowed-tools:\n  - shell\n---\nbody")
	_, warnings := DiscoverEvenerWideCommands(nil)
	if len(warnings) != 2 {
		t.Fatalf("got %d warnings, want 2: %v", len(warnings), warnings)
	}
	for _, w := range warnings {
		if !strings.Contains(w.Message, dir) {
			t.Errorf("warning %q does not name the file", w.Message)
		}
	}
}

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
