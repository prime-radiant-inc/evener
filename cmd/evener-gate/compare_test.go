package gate

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"testing"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
	"primeradiant.com/evener/gittest"
)

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func analysisOf(t *testing.T, tr *tree) *analysis {
	t.Helper()
	a, err := analyzeTree(tr)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// changesFrom are the paths at which another tree differs from this one.
func changesFrom(other, tr *tree) []change {
	var changes []change
	mode := func(tr *tree, file string) string { return cmp.Or(tr.files[file].mode, "000000") }
	for _, file := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(other.paths, tr.paths)))) {
		if other.files[file] != tr.files[file] {
			changes = append(changes, change{file, mode(tr, file), mode(other, file)})
		}
	}
	return changes
}

// heldLanes are the lanes whose result on the other tree holds for this one.
func heldLanes(t *testing.T, other, tr *tree) []string {
	t.Helper()
	var held []string
	for lane, holds := range analysisOf(t, tr).holds(changesFrom(other, tr)) {
		if holds {
			held = append(held, catalog[lane].id())
		}
	}
	return held
}

// fixtureWith returns the fixture with some files replaced, or removed when nil.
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

// The rules of one tree alone say whether a result on another holds for it, so
// they must see what only the other tree has. If they do, the two trees' rules
// always agree: whatever differs is read by a lane under both or under neither.
// The trees are random edits of every kind of file, which add, drop and delete
// imports, packages, named paths, embeds and whole-tree reads, in any
// combination, from trees that are themselves such edits.
func TestEitherTreesRulesSayWhetherAResultHolds(t *testing.T) {
	goBodies := []string{
		"",
		"import _ \"fixture.test/repo/agent/tool\"\n",
		"import _ \"fixture.test/repo/llm\"\n",
		"import _ \"fixture.test/repo/cmd/evener-new\"\n",
		"import _ \"fixture.test/repo/agent/leaf\"\n",
		"var _ = \"./cmd/evener\"\n",
		"var _ = \"fixture.test/repo/agent/...\"\n",
		"var _ = \"../../mobile-native/app.json\"\n",
		"var _ = \"cmd/evener-hub/frontend/src/other.ts\"\n",
		"var _ = \"./agent/...\"\n",
		"var _ = \"../docs/new.md\"\n",
		"var _, _ = \"../..\", \"docs\"\n",
		"import \"embed\"\n\n//go:embed *.txt data/*\nvar _ embed.FS\n",
		"import \"path/filepath\"\n\nvar _ = filepath.WalkDir(\"../..\", nil)\n",
	}
	tsBodies := []string{"export {};\n", "import x from \"../../../../llm/llm.go?raw\";\n", "const p = 'agent/leaf/leaf.go';\n", "const d = join(root, 'docs');\n"}
	names := append(slices.Sorted(maps.Keys(fixtureFiles())),
		"cmd/evener-new/new.go", "cmd/evener-new/new_test.go", "agent/extra/extra_test.go", "llm/extra.go",
		"agent/leaf/notes.txt", "agent/leaf/data/seed.go", "llm/data/seed.go",
		"mobile-native/src/new.ts", "docs/new.md", "docs/tool/tool.go", "agent/testdata/new.txt", "install.sh",
		"agent/leaf/go.mod", "docs/tool/go.mod")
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
			case kind == 2 && strings.HasSuffix(name, ".ts"):
				contents[name], modes[name] = "../../agent", linkMode
			case path.Base(name) == "go.mod":
				contents[name] = "module nested.test\n"
			case strings.HasSuffix(name, ".go"):
				contents[name] = fmt.Sprintf("package p%d\n\n%s", random.IntN(3), pick(goBodies))
			case cilanes.TypeScriptTreeOf(name) != "":
				contents[name] = pick(tsBodies)
			default:
				contents[name] = fmt.Sprintf("%d\n", random.IntN(3))
			}
		}
		edited := memoryTree(contents)
		for name, file := range edited.files {
			if modes[name] != "" {
				file.mode = modes[name]
			} else if old, ok := from.files[name]; ok && old.blob == file.blob {
				file.mode = old.mode
			}
			edited.files[name] = file
		}
		return edited, contents
	}

	before, contents := memoryTree(fixtureFiles()), fixtureFiles()
	held := 0
	for step := range 400 {
		after, edited := edit(before, contents)
		forth, back := heldLanes(t, before, after), heldLanes(t, after, before)
		if !slices.Equal(forth, back) {
			t.Fatalf("seed %d step %d: %+v\nresults that hold by the later tree's rules %q\nand by the earlier one's %q", seed, step, changesFrom(before, after), forth, back)
		}
		if len(forth) < len(catalog) {
			held += len(forth)
		}
		if step%8 == 7 {
			before, contents = memoryTree(fixtureFiles()), fixtureFiles()
		} else {
			before, contents = after, edited
		}
	}
	if held == 0 {
		t.Fatal("no result outlived any change, so the property says nothing")
	}
}

// What a tree lacks or has more of than the one that passed counts like what it
// changed, whichever of the two it is.
func TestAPathOnlyOneTreeHasCountsAgainstAResult(t *testing.T) {
	wholeTree := []string{"lint-repository", "go-dependency-review", "timing-budget"}
	leafLanes := slices.Concat(wholeTree, goSourceLanes, fuzzLanes, agentTestLanes, agentRaceLanes)
	leaf := fixtureFiles()["agent/leaf/leaf.go"]
	base := map[string]*string{
		"agent/leaf/listing_test.go": new("package leaf\n\nimport \"os\"\n\nvar _, _ = os.ReadDir(\"../../docs/plans\")\n"),
		"docs/plans/one.md":          new("one\n"),
		"cmd/evener-doctor/uses.go":  new("package doctor\n\nimport _ \"fixture.test/repo/agent/extra\"\n"),
		"agent/extra/extra.go":       new("package extra\n"),
	}
	for name, tc := range map[string]struct {
		edits map[string]*string
		reads []string
	}{
		"a leaf package's source":            {map[string]*string{"agent/leaf/leaf.go": new(leaf + "\n// more\n")}, leafLanes},
		"a source file one tree lacks":       {map[string]*string{"agent/leaf/leaf.go": nil}, leafLanes},
		"a source file of another name":      {map[string]*string{"agent/leaf/leaf.go": nil, "agent/leaf/renamed.go": new(leaf)}, leafLanes},
		"a test one tree lacks":              {map[string]*string{"agent/session/session_test.go": nil}, leafLanes},
		"a package one tree lacks":           {map[string]*string{"agent/fresh/fresh.go": new("package fresh\n")}, leafLanes},
		"a file in a directory a test lists": {map[string]*string{"docs/plans/two.md": new("two\n")}, slices.Concat(wholeTree, fuzzLanes, agentTestLanes, agentRaceLanes)},
		// The package that imports it is in another module, and still does.
		"an imported package one tree lacks": {map[string]*string{"agent/extra/extra.go": nil}, slices.Concat(leafLanes, restPartLanes)},
		// The hub embeds it, cmd/evener imports the hub, and agent/leaf's tests
		// build cmd/evener. Every other package does without it.
		"an embedded file one tree lacks": {map[string]*string{"cmd/evener-hub/frontend/dist/PLACEHOLDER": nil}, slices.DeleteFunc(allLaneIDs(), func(id string) bool {
			return id == "race-module-shards/nonagent" || slices.Contains(slices.Concat(repoPartLanes, restPartLanes, []string{"tests-parts/root-index", "race-root-parts/index"}), id)
		})},
		"a file nothing can place": {map[string]*string{"install.sh": new("new\n")}, allLaneIDs()},
		"the workflow":             {map[string]*string{workflowFile: new(fixtureWorkflow() + "# more\n")}, allLaneIDs()},
	} {
		t.Run(name, func(t *testing.T) {
			edits := maps.Clone(base)
			maps.Copy(edits, tc.edits)
			one, other := memoryTree(fixtureWith(base)), memoryTree(fixtureWith(edits))
			want := slices.DeleteFunc(allLaneIDs(), func(id string) bool { return slices.Contains(tc.reads, id) })
			for _, pair := range [][2]*tree{{one, other}, {other, one}} {
				if held := heldLanes(t, pair[0], pair[1]); !slices.Equal(held, want) {
					t.Errorf("results that hold = %q\nwant %q", held, want)
				}
			}
		})
	}
}

func TestAChangedModeCountsAgainstAResult(t *testing.T) {
	after := memoryTree(fixtureFiles())
	after.files["mobile-native/app.json"] = treeFile{mode: "100755", blob: after.files["mobile-native/app.json"].blob}
	if held := heldLanes(t, memoryTree(fixtureFiles()), after); slices.Contains(held, "native") || slices.Contains(held, "race-module-shards/nonagent") {
		t.Errorf("results that hold = %q", held)
	}
}

// A symbolic link gives its target a path no rule knows, so every lane reads
// the target from then on, whether the link leads to the file or to a directory
// above it.
func TestEveryLaneReadsWhatALinkLeadsTo(t *testing.T) {
	const changed = "agent/leaf/leaf.go"
	for _, target := range []string{"../../agent/leaf/leaf.go", "../../agent"} {
		files := fixtureWith(map[string]*string{"mobile-native/src/link": &target})
		linked := func(leaf string) *tree {
			files[changed] = leaf
			tr := memoryTree(files)
			tr.files["mobile-native/src/link"] = treeFile{mode: linkMode, blob: tr.files["mobile-native/src/link"].blob}
			return tr
		}
		if held := heldLanes(t, linked("package leaf\n"), linked("package leaf\n\n// more\n")); len(held) != 0 {
			t.Errorf("with a link to %s, %s changed and %q hold", target, changed, held)
		}
	}
}

// A submodule's files are not in the tree, so nothing shows who reads them.
func TestEveryLaneReadsASubmodulesCommit(t *testing.T) {
	at := func(commit string) *tree {
		tr := memoryTree(fixtureWith(map[string]*string{"mobile-native/vendored": &commit}))
		tr.files["mobile-native/vendored"] = treeFile{mode: submoduleMode, blob: digest([]byte(commit))}
		return tr
	}
	if held := heldLanes(t, at("one"), at("two")); len(held) != 0 {
		t.Errorf("%q hold", held)
	}
}

// git's own answer is read as it stands: identical commits, names a line could
// not hold, and modes on both sides.
func TestChangesAreReadFromGit(t *testing.T) {
	g := newLedger(t)
	base := g.resolve("HEAD")
	odd := "docs/a \"quoted\"\nname\té.md"
	middle := g.commit(map[string]*string{odd: new("odd\n"), "docs/" + base: new("named like a commit\n")})
	tip := g.commit(map[string]*string{odd: nil, "llm/llm.go": new("package llm\n\n// more\n")})
	gittest.Run(t, g.repo, "commit", "-q", "--allow-empty", "-m", "the same files")
	same := g.resolve("HEAD")

	if none, err := (store{g.repo}).changes(tip, nil); err != nil || len(none) != 0 {
		t.Errorf("no commits differ at %v, %v", none, err)
	}
	got, err := store{g.repo}.changes(tip, []string{base, middle, same, tip})
	if err != nil {
		t.Fatal(err)
	}
	const absent, file = "000000", "100644"
	want := map[string][]change{
		base:   {{"docs/" + base, file, absent}, {"llm/llm.go", file, file}},
		middle: {{odd, absent, file}, {"llm/llm.go", file, file}},
		same:   nil,
		tip:    nil,
	}
	if len(got) != len(want) {
		t.Errorf("changes of %d commits, want %d", len(got), len(want))
	}
	for commit := range want {
		if !slices.Equal(got[commit], want[commit]) {
			t.Errorf("%s: %+v\nwant %+v", commit, got[commit], want[commit])
		}
	}
}
