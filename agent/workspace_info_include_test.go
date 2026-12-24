package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// openWorkspaceRootFor opens the directory holding path as the workspace root
// the build-hint parsers read through, returning it with path's base name.
func openWorkspaceRootFor(t *testing.T, path string) (*os.Root, string) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, filepath.Base(path)
}

func makefileTargetsAt(t *testing.T, path string) []string {
	t.Helper()
	return parseMakefileTargets(openWorkspaceRootFor(t, path))
}

func packageJSONScriptsAt(t *testing.T, path string) []string {
	t.Helper()
	return parsePackageJsonScripts(openWorkspaceRootFor(t, path))
}

// TestParseMakefileTargetsFollowsIncludes pins the split-Makefile shape: rules
// live in make/*.mk and the root holds only variables and the include line. A
// parser that reads the root alone returns variable names here, which is worse
// than returning nothing — the caller checks len(targets) > 0 and publishes
// the garbage.
func TestParseMakefileTargetsFollowsIncludes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "make"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Makefile", "LDFLAGS := -X main.X=1\nGO_MODULES := . agent\n\n.DEFAULT_GOAL := build\n\ninclude $(dir $(lastword $(MAKEFILE_LIST)))make/*.mk\n")
	write("make/building.mk", ".PHONY: build\n\nbuild:\n\t@echo build\n")
	write("make/testing.mk", ".PHONY: test vet\n\ntest:\n\t@echo test\n\nvet:\n\t@echo vet\n")

	got := makefileTargetsAt(t, filepath.Join(root, "Makefile"))

	for _, want := range []string{"build", "test", "vet"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing target %q; got %v", want, got)
		}
	}
	for _, unwanted := range []string{"LDFLAGS", "GO_MODULES"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("variable %q reported as a target; got %v", unwanted, got)
		}
	}
}

// TestParseMakefileTargetsSkipsPlainEqualsAssignment pins the missing
// operator in makefileAssignment: it matched ":=", "::=", "+=" and "?=" but
// not a plain "=" (GNU make's recursive assignment). A plain-"=" line whose
// value contains a colon is then indistinguishable from a rule declaration
// — the assignment check doesn't recognize it as an assignment, so the
// target-line check finds the first ":" in the value and mines bogus
// targets out of it. make/fuzzing.mk's `FUZZ_SEED_REPLAY = for m in …`
// escaped this only because its value happens to hold no colon; this
// fixture's value does.
func TestParseMakefileTargetsSkipsPlainEqualsAssignment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(root, "Makefile"),
		[]byte("REPLAY = for m in $(mods); do sed 's:a:b:' \"$$m\"; done\n\nbuild:\n\t@echo build\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	got := makefileTargetsAt(t, filepath.Join(root, "Makefile"))

	if !slices.Contains(got, "build") {
		t.Errorf("missing target %q; got %v", "build", got)
	}
	for _, unwanted := range []string{"REPLAY", "=", "for", "m", "in", "do", "sed"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("bogus target %q mined from the plain-\"=\" assignment's value; got %v", unwanted, got)
		}
	}
}

// TestScanWorkspaceDoesNotReadMakefileIncludesOutsideWorkspace protects the
// workspace boundary: Make may follow arbitrary include paths, but collecting
// prompt metadata must not read target names from outside the selected root.
func TestScanWorkspaceDoesNotReadMakefileIncludesOutsideWorkspace(t *testing.T) {
	t.Parallel()

	tests := map[string]func(t *testing.T, root, external string) string{
		"absolute path": func(_ *testing.T, _, external string) string {
			return external
		},
		"parent traversal": func(_ *testing.T, _, _ string) string {
			return "../outside.mk"
		},
		"escaping symlink": func(t *testing.T, root, external string) string {
			link := filepath.Join(root, "linked.mk")
			if err := os.Symlink(external, link); err != nil {
				t.Skipf("creating symlink: %v", err)
			}
			return "linked.mk"
		},
	}

	for name, includePath := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			root := filepath.Join(parent, "workspace")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			external := filepath.Join(parent, "outside.mk")
			if err := os.WriteFile(external, []byte("outside-secret-target:\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			include := includePath(t, root, external)
			makefile := "include " + include + "\n\ninside-target:\n"
			if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o600); err != nil {
				t.Fatal(err)
			}

			buildInfo := ScanWorkspace(root).BuildInfo
			if !strings.Contains(buildInfo, "inside-target") {
				t.Fatalf("workspace target missing from build info: %q", buildInfo)
			}
			if strings.Contains(buildInfo, "outside-secret-target") {
				t.Fatalf("external target escaped into build info: %q", buildInfo)
			}
		})
	}
}
