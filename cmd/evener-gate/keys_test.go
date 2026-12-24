package gate

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func keysOf(t *testing.T, tr *tree) map[string]string {
	t.Helper()
	a, err := analyzeTree(tr)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := a.keys()
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// changedKeys are the lanes whose keys differ between two trees.
func changedKeys(t *testing.T, before, after *tree) []string {
	t.Helper()
	old, now := keysOf(t, before), keysOf(t, after)
	return slices.DeleteFunc(allLaneIDs(), func(id string) bool { return old[id] == now[id] })
}

// changedPaths are the paths git diff --no-renames would list.
func changedPaths(before, after *tree) []string {
	var changed []string
	for _, file := range slices.Concat(before.paths, after.paths) {
		if before.files[file] != after.files[file] {
			changed = append(changed, file)
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed)
}

// with returns the fixture with some files replaced, or removed when nil.
func fixtureWith(edits map[string]*string) map[string]string {
	files := fixtureFiles()
	for name, content := range edits {
		if content == nil {
			delete(files, name)
		} else {
			files[name] = *content
		}
	}
	return files
}

// A key stands for a result, so it must change whenever the rule says the
// change can reach the lane. The changes are random edits of every kind of
// file, with contents that add and drop imports, named paths and whole-tree
// reads, in any combination, from trees that are themselves such edits.
func TestEveryLaneAChangeRunsHasANewKey(t *testing.T) {
	goBodies := []string{
		"",
		"import _ \"fixture.test/repo/agent/tool\"\n",
		"import _ \"fixture.test/repo/llm\"\n",
		"import _ \"fixture.test/repo/cmd/evener-new\"\n",
		"var _ = \"./cmd/evener\"\n",
		"var _ = \"../../mobile-native/app.json\"\n",
		"var _ = \"cmd/evener-hub/frontend/src/other.ts\"\n",
		"var _ = \"./agent/...\"\n",
		"var _ = \"../docs/new.md\"\n",
		"var _, _ = \"../..\", \"docs\"\n",
		"import \"path/filepath\"\n\nvar _ = filepath.WalkDir(\"../..\", nil)\n",
	}
	tsBodies := []string{"export {};\n", "import x from \"../../../../llm/llm.go?raw\";\n", "const p = 'agent/leaf/leaf.go';\n", "const d = join(root, 'docs');\n"}
	names := append(slices.Sorted(maps.Keys(fixtureFiles())),
		"cmd/evener-new/new.go", "cmd/evener-new/new_test.go", "agent/extra/extra_test.go", "llm/extra.go",
		"mobile-native/src/new.ts", "docs/new.md", "agent/testdata/new.txt", "install.sh")
	fixed := []string{"go.work", "go.mod", "agent/go.mod", "llm/go.mod", workflowFile}
	names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(fixed, name) })

	const seed = 8
	random := rand.New(rand.NewPCG(seed, seed))
	pick := func(from []string) string { return from[random.IntN(len(from))] }
	edit := func(from *tree, contents map[string]string) (*tree, map[string]string) {
		contents = maps.Clone(contents)
		modes := map[string]string{}
		for range 1 + random.IntN(3) {
			name := pick(names)
			_, exists := contents[name]
			switch kind := random.IntN(5); {
			case exists && kind == 0:
				delete(contents, name)
			case exists && kind == 1:
				modes[name] = "100755"
			case strings.HasSuffix(name, ".go"):
				contents[name] = fmt.Sprintf("package p%d\n\n%s", random.IntN(3), pick(goBodies))
			case typeScriptTreeOf(name) != "":
				contents[name] = pick(tsBodies)
			default:
				contents[name] = fmt.Sprintf("%d\n", random.IntN(3))
			}
		}
		edited := memoryTree(contents)
		for name, file := range edited.files {
			if modes[name] != "" {
				file.mode = modes[name]
			} else if old, ok := from.files[name]; ok {
				file.mode = old.mode
			}
			edited.files[name] = file
		}
		return edited, contents
	}

	before, contents := memoryTree(fixtureFiles()), fixtureFiles()
	stable := 0
	for step := range 200 {
		after, edited := edit(before, contents)
		changed := changedPaths(before, after)
		if len(changed) == 0 {
			continue
		}
		ws, err := loadWorkspace(after)
		if err != nil {
			t.Fatal(err)
		}
		p, renewed := reachedBy(ws, changed), changedKeys(t, before, after)
		for _, id := range allLaneIDs() {
			if p.runs(id) && !slices.Contains(renewed, id) {
				t.Fatalf("seed %d step %d: changing %q runs %s, and its key did not change", seed, step, changed, id)
			}
		}
		stable += len(catalog) - len(renewed)
		if step%8 == 7 {
			before, contents = memoryTree(fixtureFiles()), fixtureFiles()
		} else {
			before, contents = after, edited
		}
	}
	if stable == 0 {
		t.Fatal("no key survived any change, so the property says nothing")
	}
}

func TestKeysThatChange(t *testing.T) {
	leafLanes := []string{
		"static-build", "lint-golangci", "lint-tagged", "lint-repository", "fuzz-checks", "go-dependency-review",
		"race-module-shards/agent-1", "race-module-shards/agent-2", "tests-parts/nonroot", "fuzz",
	}
	leaf := fixtureFiles()["agent/leaf/leaf.go"]
	for name, tc := range map[string]struct {
		edits map[string]*string
		want  []string
	}{
		"a leaf package's source":            {map[string]*string{"agent/leaf/leaf.go": new(leaf + "\n// more\n")}, leafLanes},
		"a leaf package's source is deleted": {map[string]*string{"agent/leaf/leaf.go": nil}, leafLanes},
		"a leaf package's source is renamed": {map[string]*string{"agent/leaf/leaf.go": nil, "agent/leaf/renamed.go": new(leaf)}, leafLanes},
		"a new package nothing imports":      {map[string]*string{"agent/fresh/fresh.go": new("package fresh\n")}, leafLanes},
		"a file nothing can place":           {map[string]*string{"install.sh": new("new\n")}, allLaneIDs()},
		"the workflow":                       {map[string]*string{workflowFile: new(fixtureWorkflow() + "# more\n")}, allLaneIDs()},
		"an embedded file": {map[string]*string{"cmd/evener-hub/frontend/dist/PLACEHOLDER": new("built\n")}, slices.DeleteFunc(allLaneIDs(), func(id string) bool {
			// Neither the Go analyzers nor the llm module read it.
			return slices.Contains([]string{"lint-golangci", "lint-tagged", "fuzz-checks", "race-module-shards/nonagent"}, id)
		})},
	} {
		t.Run(name, func(t *testing.T) {
			got := changedKeys(t, memoryTree(fixtureFiles()), memoryTree(fixtureWith(tc.edits)))
			want := slices.Sorted(slices.Values(tc.want))
			if got = slices.Sorted(slices.Values(got)); !slices.Equal(got, want) {
				t.Fatalf("new keys = %q\nwant %q", got, want)
			}
		})
	}
}

func TestModeOnlyChangeRenewsKeys(t *testing.T) {
	after := memoryTree(fixtureFiles())
	after.files["mobile-native/app.json"] = treeFile{mode: "100755", blob: after.files["mobile-native/app.json"].blob}
	renewed := changedKeys(t, memoryTree(fixtureFiles()), after)
	if !slices.Contains(renewed, "native") || !slices.Contains(renewed, "race-module-shards/nonagent") {
		t.Errorf("only %q have new keys", renewed)
	}
}

// A symbolic link gives its target a path no rule knows, so every lane
// depends on the target from then on, whether the link leads to the file or
// to a directory above it.
func TestEveryLaneDependsOnWhatALinkLeadsTo(t *testing.T) {
	const changed = "agent/leaf/leaf.go"
	for _, target := range []string{"../../agent/leaf/leaf.go", "../../agent"} {
		files := fixtureWith(map[string]*string{"mobile-native/src/link": &target})
		linked := func(leaf string) *tree {
			files[changed] = leaf
			tr := memoryTree(files)
			tr.files["mobile-native/src/link"] = treeFile{mode: linkMode, blob: tr.files["mobile-native/src/link"].blob}
			return tr
		}
		renewed := changedKeys(t, linked("package leaf\n"), linked("package leaf\n\n// more\n"))
		if !slices.Equal(renewed, allLaneIDs()) {
			t.Errorf("with a link to %s, changing %s renews only %q", target, changed, renewed)
		}
	}
}

// A submodule's files are not in the tree, so nothing shows who reads them.
func TestEveryLaneDependsOnASubmodulesCommit(t *testing.T) {
	at := func(commit string) *tree {
		tr := memoryTree(fixtureWith(map[string]*string{"mobile-native/vendored": &commit}))
		tr.files["mobile-native/vendored"] = treeFile{mode: submoduleMode, blob: digest([]byte(commit))}
		return tr
	}
	if renewed := changedKeys(t, at("one"), at("two")); !slices.Equal(renewed, allLaneIDs()) {
		t.Errorf("only %q have new keys", renewed)
	}
}

// An engine with other rules may have left out an input this one covers, so
// its proofs must not match.
func TestAnotherEngineGivesOtherKeys(t *testing.T) {
	ours := keysOf(t, memoryTree(fixtureFiles()))
	version := engineVersion
	t.Cleanup(func() { engineVersion = version })
	engineVersion = func() string { return digest([]byte("another engine")) }
	for id, key := range keysOf(t, memoryTree(fixtureFiles())) {
		if key == ours[id] {
			t.Errorf("%s has the same key", id)
		}
	}
}
