package cilanes

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-cilanes/reach/reachtest"
	"primeradiant.com/evener/gittest"
)

func TestMain(m *testing.M) {
	remove, err := gittest.IsolateProcess()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	remove()
	os.Exit(code)
}

// outputsOf commits the edits to the fixture, a nil content removing the file,
// and returns what the plan of that commit prints.
func outputsOf(t *testing.T, extra map[string]string, edits map[string]*string) map[string]string {
	t.Helper()
	files := reachtest.Files()
	maps.Copy(files, extra)
	root := reachtest.Commit(t, files)
	for name, content := range edits {
		full := filepath.Join(root, filepath.FromSlash(name))
		if content == nil {
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(*content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "--allow-empty", "-m", "change")
	var stdout, stderr strings.Builder
	if code := Run([]string{"--repo", root, "--base", "HEAD^"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
	}
	return parseOutputs(t, stdout.String())
}

// Source that globs a directory reads each file in it, and a package whose
// //go:embed pattern matches nothing does not load, so the lanes that load
// every package read an embedded file. Neither shows in a list of the paths
// source names.
func TestAChangeRunsTheLanesThatFindTheFileWithoutNamingIt(t *testing.T) {
	leaf := reachtest.Files()["agent/leaf/leaf.go"]
	for name, tc := range map[string]struct {
		extra map[string]string
		edits map[string]*string
		runs  []string
	}{
		"a Go file that a TypeScript test globs": {
			map[string]string{"appwire-client/typescript/errors.test.ts": "const go = import.meta.glob([\"../../agent/leaf/*.go\", \"!../../agent/leaf/*_test.go\"], { eager: true });\n"},
			map[string]*string{"agent/leaf/leaf.go": new(leaf + "\n// more\n")},
			[]string{"native", "api-package"},
		},
		"the one file that an embed pattern matches": {
			nil,
			map[string]*string{"cmd/evener-hub/frontend/dist/PLACEHOLDER": nil},
			[]string{"lint-golangci", "lint-tagged", "fuzz-checks"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var skip []string
			if err := json.Unmarshal([]byte(outputsOf(t, tc.extra, tc.edits)["skip"]), &skip); err != nil {
				t.Fatal(err)
			}
			for _, job := range tc.runs {
				if slices.Contains(skip, job) {
					t.Errorf("%s is skipped", job)
				}
			}
		})
	}
}

// git reports a moved file under its new name alone unless renames are
// turned off, which would hide the package the file left. Real git, because
// the property is what git diff reports.
func TestRunReportsBothSidesOfAMove(t *testing.T) {
	root := reachtest.Commit(t, reachtest.Files())
	gittest.Run(t, root, "mv", "agent/leaf/leaf.go", "cmd/evener-doctor/leaf.go")
	gittest.Run(t, root, "commit", "-q", "-m", "move")

	var stdout, stderr strings.Builder
	if code := Run([]string{"--repo", root, "--base", "HEAD^"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
	}
	got := parseOutputs(t, stdout.String())
	// The agent side runs every race-module-shards agent part and the root side
	// the rest parts, so neither appears among the exclusions.
	want := map[string]string{
		"skip":                       `["web-unit","web-browser","native","api-package","hub-integration"]`,
		"exclude_tests_parts":        `[{"scope":"root-hub-1"},{"scope":"root-hub-2"},{"scope":"root-cli"},{"scope":"root-repo"},{"scope":"root-index"},{"scope":"root-internal"}]`,
		"exclude_race_root_parts":    `[{"part":"hub-1"},{"part":"hub-2"},{"part":"hub-3"},{"part":"hub-4"},{"part":"cli"},{"part":"repo"},{"part":"index"},{"part":"internal"}]`,
		"exclude_race_module_shards": `[{"scope":"nonagent"}]`,
		"exclude_fuzz_parts":         `[]`,
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %s, want %s", name, got[name], value)
		}
	}
}

// A symbolic link gives what it leads to a second path, and one that a change
// takes away is not in the tree the plan reads.
func TestRemovingALinkRunsEveryLane(t *testing.T) {
	root := reachtest.Commit(t, reachtest.Files())
	link := filepath.Join(root, "mobile-native", "src", "link")
	if err := os.Symlink("../../agent", link); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "link")
	gittest.Run(t, root, "rm", "-q", "mobile-native/src/link")
	gittest.Run(t, root, "commit", "-q", "-m", "no link")

	var stdout, stderr strings.Builder
	if code := Run([]string{"--repo", root, "--base", "HEAD^"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
	}
	if got := parseOutputs(t, stdout.String())["skip"]; got != `[]` {
		t.Errorf("skip = %s", got)
	}
}

// The workflow runs every lane when the classifier fails, so a failure must
// write no outputs at all: a partial set could skip lanes nothing decided.
func TestRunWritesNoOutputsWhenItCannotDiff(t *testing.T) {
	root := reachtest.Commit(t, reachtest.Files())

	var stdout, stderr strings.Builder
	if code := Run([]string{"--repo", root, "--base", "no-such-revision"}, &stdout, &stderr); code == 0 {
		t.Fatal("exit 0 for a base that does not exist")
	}
	if stdout.Len() != 0 {
		t.Fatalf("wrote outputs on failure: %q", stdout.String())
	}
}

func TestRunRequiresABase(t *testing.T) {
	root := reachtest.Commit(t, reachtest.Files())

	var stdout, stderr strings.Builder
	if code := Run([]string{"--repo", root}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d without --base, want 2", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("wrote outputs on a usage error: %q", stdout.String())
	}
}

// A Go file that does not parse leaves the import graph unknown, so the
// classifier fails and the workflow runs everything.
func TestRunFailsOnUnparsableGo(t *testing.T) {
	root := reachtest.Commit(t, reachtest.Files())
	if err := os.WriteFile(filepath.Join(root, "agent", "leaf", "leaf.go"), []byte("package leaf\nfunc {"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-q", "-am", "broken")

	var stdout, stderr strings.Builder
	if code := Run([]string{"--repo", root, "--base", "HEAD^"}, &stdout, &stderr); code == 0 {
		t.Fatal("exit 0 for a tree whose Go does not parse")
	}
	if stdout.Len() != 0 {
		t.Fatalf("wrote outputs on failure: %q", stdout.String())
	}
}
