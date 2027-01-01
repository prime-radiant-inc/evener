package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/internal/bundled"
)

func TestPortableProjectDirectory(t *testing.T) {
	// The project root is what discovery resolves before it scans.
	root := fixtureRoot(t)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := writeSkillFile(t, filepath.Join(root, ".agents", "skills", "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nPORTABLE_31ac\n")
	catalog := Discover(execenv.NewLocalExecutionEnvironment(root), DiscoverOptions{HomeDir: t.TempDir()})
	if got := catalog.Entries["probe"].Meta.SkillFile; got != want {
		t.Fatalf("source=%q want=%q", got, want)
	}
}

func TestSkillDiscoveryPrecedence(t *testing.T) {
	// Only the project root goes through discovery's resolution; the rest are
	// reported back as they are passed here.
	root, home, user, extra1, extra2, plug := fixtureRoot(t), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(root, "nested")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	opts := DiscoverOptions{HomeDir: home, UserSkillsDir: user, ExtraDirs: []string{extra1, extra2}, Plugins: []PluginSource{{Name: "plug", Dir: plug}}}
	initial := Discover(env, opts)
	name := "doctoring-evener"
	previous := "bundled://" + name + "/SKILL.md"
	if got := initial.Entries[name].Meta.SkillFile; got != previous {
		t.Fatalf("embedded source=%q want=%q", got, previous)
	}
	roots := []string{filepath.Join(home, ".agents", "skills"), user, filepath.Join(root, ".agents", "skills"), filepath.Join(root, "skills"), filepath.Join(cwd, ".agents", "skills"), filepath.Join(cwd, "skills"), extra1, extra2}
	for _, dir := range roots {
		want := writeSkillFile(t, filepath.Join(dir, "fixture"), "SKILL.md", "---\nname: "+name+"\ndescription: fixture\n---\nPRECEDENCE_1\n")
		c := Discover(env, opts)
		if got := c.Entries[name].Meta.SkillFile; got != want {
			t.Fatalf("winner=%q want=%q", got, want)
		}
		found := false
		for _, d := range c.Diagnostics {
			if d.Category == "collision" && d.Name == name && d.Source == want && d.OtherSource == previous {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing collision winner=%q displaced=%q: %+v", want, previous, c.Diagnostics)
		}
		previous = want
	}
	bare := writeSkillFile(t, filepath.Join(extra2, "qualified"), "SKILL.md", "---\nname: plug:probe\ndescription: fixture\n---\nQUALIFIED_1\n")
	winner := writeSkillFile(t, filepath.Join(plug, "skills", "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\nuser-invocable: \"true\"\n---\nINVALID_1\n")
	c := Discover(env, opts)
	d, err := c.ResolveExact("plug:probe")
	if err != nil || !d.Unavailable || d.Meta.Name != "probe" || d.Meta.SkillFile != winner {
		t.Fatalf("invalid plugin winner=%+v err=%v", d, err)
	}
	found := false
	for _, diag := range c.Diagnostics {
		if diag.Category == "collision" && diag.Source == winner && diag.OtherSource == bare {
			found = true
		}
	}
	if !found {
		t.Fatalf("qualified collision missing: %+v", c.Diagnostics)
	}
}

// projectSkills returns the non-bundled skills discovery found for env, keyed
// by catalog name with the SKILL.md each one came from.
func projectSkills(env execenv.ExecutionEnvironment, extraDirs ...string) map[string]string {
	found := map[string]string{}
	for name, d := range Discover(env, DiscoverOptions{ExtraDirs: extraDirs}).Entries {
		if !d.Bundled && !d.Unavailable {
			found[name] = d.Meta.SkillFile
		}
	}
	return found
}

// Discovery walks every directory from the git root down to the working
// directory, nearer directories shadow farther ones, and extra directories
// shadow them all, the later extra winning.
func TestSkillDiscoveryWalksGitRootToCwdThenExtraDirs(t *testing.T) {
	root := fixtureRoot(t)
	project := filepath.Join(root, "project")
	cwd := filepath.Join(project, "nested")
	extraFirst, extraLast := t.TempDir(), t.TempDir()
	const doc = "---\nname: %s\ndescription: fixture\n---\nbody\n"
	write := func(dir, name string) string {
		return writeSkillFile(t, filepath.Join(dir, name), "SKILL.md", strings.ReplaceAll(doc, "%s", name))
	}
	rootDir, projectDir, cwdDir := filepath.Join(root, "skills"), filepath.Join(project, "skills"), filepath.Join(cwd, "skills")
	write(rootDir, "shared")
	write(projectDir, "shared")
	cwdShared := write(cwdDir, "shared")
	rootOnly, projectOnly, cwdOnly := write(rootDir, "root-only"), write(projectDir, "project-only"), write(cwdDir, "cwd-only")
	write(extraFirst, "shared")
	extraShared := write(extraLast, "shared")
	extraOnly := write(extraLast, "extra-only")

	withGit := &agenttest.FakeEnv{WorkDir: cwd, GitRoot: root}
	want := map[string]string{"shared": cwdShared, "root-only": rootOnly, "project-only": projectOnly, "cwd-only": cwdOnly}
	if got := projectSkills(withGit); !reflect.DeepEqual(got, want) {
		t.Fatalf("skills from the git root to cwd = %v, want %v", got, want)
	}

	// A missing extra directory is skipped without hiding the others.
	wantWithExtras := map[string]string{"shared": extraShared, "root-only": rootOnly, "project-only": projectOnly, "cwd-only": cwdOnly, "extra-only": extraOnly}
	if got := projectSkills(withGit, extraFirst, filepath.Join(root, "missing-extra"), extraLast); !reflect.DeepEqual(got, wantWithExtras) {
		t.Fatalf("skills with extra directories = %v, want %v", got, wantWithExtras)
	}

	// Without a git root, discovery stays in the working directory.
	wantLocal := map[string]string{"shared": cwdShared, "cwd-only": cwdOnly}
	if got := projectSkills(&agenttest.FakeEnv{WorkDir: cwd}); !reflect.DeepEqual(got, wantLocal) {
		t.Fatalf("skills without a git repository = %v, want %v", got, wantLocal)
	}
}

// A working directory that is blank or absent contributes no project skills.
// The process's own directory holds a skills directory, and so does a
// directory literally named by the whitespace, so a blank cwd read as "." or
// as a relative name would find a skill.
func TestSkillDiscoveryWithoutUsableCwdFindsNoProjectSkills(t *testing.T) {
	process := fixtureRoot(t)
	const blank = " \t "
	writeSkillFile(t, filepath.Join(process, "skills", "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nbody\n")
	writeSkillFile(t, filepath.Join(process, blank, "skills", "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nbody\n")
	t.Chdir(process)
	for name, env := range map[string]execenv.ExecutionEnvironment{
		"nil environment": nil,
		"blank cwd":       &agenttest.FakeEnv{WorkDir: blank},
		"absent cwd":      &agenttest.FakeEnv{WorkDir: filepath.Join(process, "does-not-exist")},
	} {
		t.Run(name, func(t *testing.T) {
			if got := projectSkills(env); len(got) != 0 {
				t.Fatalf("project skills = %v, want none", got)
			}
		})
	}
}

func TestSkillDiscoveryListsEveryOrdinarySkillInARoot(t *testing.T) {
	root := fixtureRoot(t)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	greet := writeSkillFile(t, filepath.Join(root, "skills", "greet"), "SKILL.md", "---\nname: greet\ndescription: fixture\n---\nGREET_1\n")
	deploy := writeSkillFile(t, filepath.Join(root, "skills", "deploy"), "SKILL.md", "---\nname: deploy\ndescription: fixture\n---\nDEPLOY_1\n")
	catalog := Discover(execenv.NewLocalExecutionEnvironment(root), DiscoverOptions{HomeDir: t.TempDir()})
	got := map[string]string{}
	for name, d := range catalog.Entries {
		if !d.Bundled && !d.Unavailable {
			got[name] = d.Meta.SkillFile
		}
	}
	if want := map[string]string{"greet": greet, "deploy": deploy}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ordinary skills = %v, want %v", got, want)
	}
}

func TestBundledSkillsUseVirtualIdentity(t *testing.T) {
	catalog := Discover(nil, DiscoverOptions{HomeDir: t.TempDir()})
	bundledCount := 0
	for name, d := range catalog.Entries {
		if !d.Bundled {
			continue
		}
		bundledCount++
		dir, ok := strings.CutPrefix(d.Meta.Dir, "bundled://")
		if !ok || !fs.ValidPath(dir) {
			t.Fatalf("bundled %q has no virtual directory: %+v", name, d.Meta)
		}
		if d.Meta.SkillFile != d.Meta.Dir+"/SKILL.md" {
			t.Fatalf("bundled %q source = %q, want %q", name, d.Meta.SkillFile, d.Meta.Dir+"/SKILL.md")
		}
		if filepath.IsAbs(d.Meta.Dir) || filepath.IsAbs(d.Meta.SkillFile) {
			t.Fatalf("bundled %q identity is a filesystem path: %+v", name, d.Meta)
		}
		if _, err := fs.Stat(bundled.Skills(), dir+"/SKILL.md"); err != nil {
			t.Fatalf("bundled %q does not name an embedded source: %v", name, err)
		}
	}
	if bundledCount == 0 {
		t.Fatal("discovery found no bundled skills")
	}
}

func TestBundledSkillLoadsFromEmbed(t *testing.T) {
	catalog := Discover(nil, DiscoverOptions{HomeDir: t.TempDir()})
	descriptor, err := catalog.ResolveExact("doctoring-evener")
	if err != nil || !descriptor.Bundled {
		t.Fatalf("doctoring-evener descriptor = %+v, error = %v", descriptor, err)
	}
	wantBytes, err := fs.ReadFile(bundled.Skills(), "doctoring-evener/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}

	loaded, diagnostics, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() = %v, diagnostics = %+v", err, diagnostics)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("Load() diagnostics = %+v, want none", diagnostics)
	}
	if !loaded.Descriptor.Bundled || loaded.Descriptor.Meta.Dir != descriptor.Meta.Dir || loaded.Descriptor.Meta.SkillFile != descriptor.Meta.SkillFile {
		t.Fatalf("Load() identity = %+v, want the bundled descriptor", loaded.Descriptor)
	}
	wantDigest := sha256.Sum256(wantBytes)
	if loaded.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Load() digest = %q, want embedded digest %q", loaded.Digest, hex.EncodeToString(wantDigest[:]))
	}
	if strings.TrimSpace(loaded.Body) == "" {
		t.Fatal("Load() returned an empty body for a bundled skill")
	}
}

func TestBundledSkillOverrideStaysNonBundled(t *testing.T) {
	extra := t.TempDir()
	want := writeSkillFile(t, filepath.Join(extra, "doctoring-evener"), "SKILL.md", "---\nname: doctoring-evener\ndescription: project override\n---\nOVERRIDE_d81f\n")
	catalog := Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{extra}})
	descriptor, ok := catalog.Entries["doctoring-evener"]
	if !ok || descriptor.Bundled || descriptor.Meta.SkillFile != want {
		t.Fatalf("override descriptor = %+v, want the project source %q", descriptor, want)
	}
	loaded, _, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() override = %v", err)
	}
	if loaded.Descriptor.Bundled || loaded.Body != "OVERRIDE_d81f\n" {
		t.Fatalf("Load() override = %+v, want non-bundled project body", loaded)
	}
	found := false
	for _, diagnostic := range catalog.Diagnostics {
		if diagnostic.Category == "collision" && diagnostic.Source == want && diagnostic.OtherSource == "bundled://doctoring-evener/SKILL.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing bundled collision diagnostic: %+v", catalog.Diagnostics)
	}
}

func TestBundledReadDocUsesVirtualDirectory(t *testing.T) {
	catalog := Discover(nil, DiscoverOptions{HomeDir: t.TempDir()})
	descriptor, err := catalog.ResolveExact("using-code-mode")
	if err != nil || !descriptor.Bundled {
		t.Fatalf("using-code-mode descriptor = %+v, error = %v", descriptor, err)
	}
	wantBytes, err := fs.ReadFile(bundled.Skills(), "using-code-mode/references/tutorial.md")
	if err != nil {
		t.Fatal(err)
	}
	content, source, err := ReadBundledDoc(descriptor, "references/tutorial.md")
	if err != nil {
		t.Fatalf("ReadBundledDoc() = %v", err)
	}
	if content != string(wantBytes) || source != "bundled://using-code-mode/references/tutorial.md" {
		t.Fatalf("ReadBundledDoc() source = %q, content matches = %v", source, content == string(wantBytes))
	}
}

// Every bundled skill discovery finds can be loaded, and neither step writes
// into the private home root.
func TestBundledDiscoveryAndLoadLeaveTheHomeRootEmpty(t *testing.T) {
	home := t.TempDir()
	catalog := Discover(nil, DiscoverOptions{HomeDir: home})
	loadedCount := 0
	for name, descriptor := range catalog.Entries {
		if !descriptor.Bundled {
			continue
		}
		loadedCount++
		if _, _, err := Load(descriptor); err != nil {
			t.Fatalf("Load(%q): %v", name, err)
		}
	}
	if loadedCount == 0 {
		t.Fatal("discovery found no bundled skills")
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("ReadDir(home): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("bundled discovery wrote into the private home root: %v", entries)
	}
}

func TestSkillDiscoveryInvalidWinnerAndDiagnostics(t *testing.T) {
	low, high := t.TempDir(), t.TempDir()
	writeSkillFile(t, filepath.Join(low, "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nLOW_1\n")
	want := writeSkillFile(t, filepath.Join(high, "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\ndisable-model-invocation: \"false\"\n---\nHIGH_1\n")
	malformed := writeSkillFile(t, filepath.Join(high, "malformed"), "SKILL.md", "---\nname: [\n---\n")
	unreadable := filepath.Join(high, "unreadable", "SKILL.md")
	if err := os.MkdirAll(unreadable, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	notDirectory := filepath.Join(t.TempDir(), "not-directory")
	if err := os.WriteFile(notDirectory, []byte("ROOT_1"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{low, high, missing, notDirectory}})
	d, err := c.Resolve("probe")
	if err != nil || !d.Unavailable || d.Meta.SkillFile != want {
		t.Fatalf("winner=%+v err=%v", d, err)
	}
	for _, view := range [][]Descriptor{c.ModelEntries(), c.UserEntries()} {
		for _, d := range view {
			if d.CatalogName == "probe" {
				t.Fatal("invalid winner advertised")
			}
		}
	}
	for source, category := range map[string]string{want: "invalid_control", malformed: "invalid_frontmatter", unreadable: "unreadable_source", missing: "unreadable_source", notDirectory: "unreadable_source"} {
		found := false
		for _, diag := range c.Diagnostics {
			if diag.Source == source && diag.Category == category {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing %s at %s: %+v", category, source, c.Diagnostics)
		}
	}
	clean := Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), UserSkillsDir: filepath.Join(t.TempDir(), "absent")})
	if len(clean.Diagnostics) != 0 {
		t.Fatalf("optional directories: %+v", clean.Diagnostics)
	}
}

func TestSkillCatalogResolutionAndViews(t *testing.T) {
	dir, one, two := t.TempDir(), t.TempDir(), t.TempDir()
	for _, f := range []struct{ name, controls string }{{"both", ""}, {"user", "disable-model-invocation: true\n"}, {"model", "user-invocable: false\n"}, {"neither", "disable-model-invocation: true\nuser-invocable: false\n"}} {
		writeSkillFile(t, filepath.Join(dir, f.name), "SKILL.md", "---\nname: "+f.name+"\ndescription: fixture\n"+f.controls+"---\nVIEW_1\n")
	}
	for _, root := range []string{one, two} {
		writeSkillFile(t, filepath.Join(root, "skills", "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nRESOLVE_1\n")
	}
	writeSkillFile(t, filepath.Join(one, "skills", "unique"), "SKILL.md", "---\nname: unique\ndescription: fixture\n---\nUNIQUE_1\n")
	c := Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{dir}, Plugins: []PluginSource{{Name: "one", Dir: one}, {Name: "two", Dir: two}}})
	d, err := c.Resolve("unique")
	if err != nil || d.CatalogName != "one:unique" || d.Meta.Name != "unique" {
		t.Fatalf("suffix=%+v err=%v", d, err)
	}
	for _, name := range []string{"missing", "unique"} {
		_, err := c.ResolveExact(name)
		var re *ResolutionError
		if !errors.As(err, &re) || re.Kind != "unknown" || re.Name != name {
			t.Fatalf("exact %s: %v", name, err)
		}
	}
	_, err = c.Resolve("probe")
	var re *ResolutionError
	if !errors.As(err, &re) || re.Kind != "ambiguous" || !reflect.DeepEqual(re.Candidates, []string{"one:probe", "two:probe"}) {
		t.Fatalf("ambiguity: %+v", err)
	}
	for _, kind := range []string{"model", "user"} {
		view := c.ModelEntries()
		want := []string{"both", "model"}
		if kind == "user" {
			view = c.UserEntries()
			want = []string{"both", "user"}
		}
		var got []string
		for _, d := range view {
			if d.Meta.Dir == filepath.Join(dir, d.Meta.Name) {
				got = append(got, d.CatalogName)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s view=%v want=%v", kind, got, want)
		}
	}
	writeSkillFile(t, filepath.Join(dir, "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nEXACT_1\n")
	c = Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{dir}, Plugins: []PluginSource{{Name: "one", Dir: one}, {Name: "two", Dir: two}}})
	if d, err := c.Resolve("probe"); err != nil || d.CatalogName != "probe" {
		t.Fatalf("exact not preferred: %+v %v", d, err)
	}
	if _, err := c.Resolve("absent:probe"); !errors.As(err, &re) || re.Kind != "unknown" {
		t.Fatalf("qualified suffix matched: %v", err)
	}
}

func TestSkillCatalogInspectionCopiesNonStringKeyMetadata(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "numeric"), "SKILL.md", "---\nname: numeric\ndescription: fixture\nmetadata:\n  1:\n    - ORIGINAL\n    - true: [ORIGINAL]\n---\nBODY\n")
	catalog := Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{dir}})
	descriptor, err := catalog.ResolveExact("numeric")
	if err != nil || descriptor.Unavailable {
		t.Fatalf("parsed descriptor=%+v err=%v", descriptor, err)
	}
	want := map[any]any{1: []any{"ORIGINAL", map[any]any{true: []any{"ORIGINAL"}}}}
	if got := descriptor.Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("discovered metadata=%#v want=%#v", got, want)
	}
	var inspection Descriptor
	for _, d := range catalog.InspectionEntries() {
		if d.CatalogName == "numeric" {
			inspection = d
		}
	}
	if got := inspection.Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("inspection metadata=%#v want=%#v", got, want)
	}
	nested := inspection.Meta.Metadata["metadata"].(map[any]any)
	nested[2] = "MUTATED"
	nested[1].([]any)[0] = "MUTATED"
	nested[1].([]any)[1].(map[any]any)[true].([]any)[0] = "MUTATED"
	if got := catalog.Entries["numeric"].Meta.Metadata["metadata"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("inspection mutation changed live metadata=%#v want=%#v", got, want)
	}
}

const directoryLinkBytes = "---\nname: linked-probe\ndescription: fixture\n---\nLINKED_BYTES_3689\n"

func directoryLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func checkDirectoryLinkLoad(t *testing.T, d Descriptor, name, source, content string) {
	t.Helper()
	if d.CatalogName != name || d.Meta.Name != "linked-probe" || d.Meta.SkillFile != source || d.Meta.Dir != filepath.Dir(source) || d.Unavailable {
		t.Fatalf("descriptor=%+v want name=%s source=%s", d, name, source)
	}
	loaded, diagnostics, err := Load(d)
	digest := sha256.Sum256([]byte(content))
	if err != nil || len(diagnostics) != 0 || loaded.Digest != hex.EncodeToString(digest[:]) || loaded.Body != "LINKED_BYTES_3689\n" {
		t.Fatalf("loaded=%+v diagnostics=%+v err=%v", loaded, diagnostics, err)
	}
	rendered := Render(loaded)
	document := decodeSkillDocument(t, rendered.Content)
	if document.Name != name || document.Source != source || document.BaseDirectory != filepath.Dir(source) || document.Instructions != "LINKED_BYTES_3689\n" {
		t.Fatalf("document=%+v", document)
	}
	data, err := os.ReadFile(source)
	if err != nil || string(data) != content {
		t.Fatalf("preserved bytes=%q err=%v", data, err)
	}
}

// Catches ignoring child directory links, with byte-identical supported layouts as controls.
func TestSkillDirectoryLinksPersonalRegression(t *testing.T) {
	t.Parallel()
	target := filepath.Dir(writeSkillFile(t, filepath.Join(t.TempDir(), "target"), "SKILL.md", directoryLinkBytes))
	for _, layout := range []string{"real-directory", "file-link", "directory-link"} {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			child := filepath.Join(root, "installed-name")
			source := filepath.Join(child, "SKILL.md")
			switch layout {
			case "real-directory":
				writeSkillFile(t, filepath.Join(root, "installed-name"), "SKILL.md", directoryLinkBytes)
			case "file-link":
				directoryLink(t, filepath.Join(target, "SKILL.md"), source)
			case "directory-link":
				directoryLink(t, target, child)
			}
			catalog := Discover(nil, DiscoverOptions{UserSkillsDir: root})
			d, err := catalog.ResolveExact("linked-probe")
			if err != nil {
				t.Fatalf("personal %s exact resolution: %v", layout, err)
			}
			checkDirectoryLinkLoad(t, d, "linked-probe", source, directoryLinkBytes)
		})
	}
}

// Catches differences among public roots and canonicalizing linked sources to their targets.
func TestSkillDirectoryLinksPublicRoots(t *testing.T) {
	t.Parallel()
	for _, category := range []string{"home", "user", "project-agents-root", "project-root", "project-agents-cwd", "project-cwd", "extra", "plugin"} {
		for _, relative := range []bool{false, true} {
			t.Run(category+map[bool]string{false: "/absolute", true: "/relative"}[relative], func(t *testing.T) {
				project := fixtureRoot(t)
				if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
				cwd := filepath.Join(project, "nested")
				if err := os.Mkdir(cwd, 0o755); err != nil {
					t.Fatal(err)
				}
				home, user, extra, plugin := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
				opts := DiscoverOptions{HomeDir: home, UserSkillsDir: user, ExtraDirs: []string{extra}, Plugins: []PluginSource{{Name: "plug", Dir: plugin}}}
				roots := map[string]string{"home": filepath.Join(home, ".agents", "skills"), "user": user, "project-agents-root": filepath.Join(project, ".agents", "skills"), "project-root": filepath.Join(project, "skills"), "project-agents-cwd": filepath.Join(cwd, ".agents", "skills"), "project-cwd": filepath.Join(cwd, "skills"), "extra": extra, "plugin": filepath.Join(plugin, "skills")}
				root := roots[category]
				target := filepath.Dir(writeSkillFile(t, filepath.Join(t.TempDir(), "target"), "SKILL.md", directoryLinkBytes))
				before, err := os.Stat(filepath.Join(target, "SKILL.md"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(target, "collateral"), []byte("COLLATERAL_3689"), 0o644); err != nil {
					t.Fatal(err)
				}
				linkTarget := target
				if relative {
					var err error
					linkTarget, err = filepath.Rel(root, target)
					if err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(root, "installed-name")
				directoryLink(t, linkTarget, link)
				catalog := Discover(execenv.NewLocalExecutionEnvironment(cwd), opts)
				name := "linked-probe"
				if category == "plugin" {
					name = "plug:linked-probe"
				}
				d, err := catalog.ResolveExact(name)
				if err != nil {
					t.Fatal(err)
				}
				checkDirectoryLinkLoad(t, d, name, filepath.Join(link, "SKILL.md"), directoryLinkBytes)
				for _, view := range [][]Descriptor{catalog.ModelEntries(), catalog.UserEntries()} {
					if !slices.ContainsFunc(view, func(d Descriptor) bool { return d.CatalogName == name }) {
						t.Fatalf("not advertised: %s", name)
					}
				}
				for _, entry := range catalog.InspectionEntries() {
					if entry.Meta.Dir != "" || entry.Meta.SkillFile != "" {
						t.Fatalf("inspection paths=%+v", entry)
					}
				}
				collateral, err := os.ReadFile(filepath.Join(d.Meta.Dir, "collateral"))
				if err != nil || string(collateral) != "COLLATERAL_3689" {
					t.Fatalf("collateral=%q err=%v", collateral, err)
				}
				old := map[string]SkillMeta{}
				ScanSkillsDir(root, old)
				meta, ok := old["linked-probe"]
				if !ok || meta.SkillFile != filepath.Join(link, "SKILL.md") {
					t.Fatalf("older scanner=%+v", old)
				}
				body, err := loadSkillBody(meta)
				if err != nil || body != "LINKED_BYTES_3689\n" {
					t.Fatalf("older body=%q err=%v", body, err)
				}
				stored, err := os.Readlink(link)
				if err != nil || stored != linkTarget {
					t.Fatalf("link changed=%q err=%v", stored, err)
				}
				after, err := os.Stat(filepath.Join(target, "SKILL.md"))
				if err != nil || after.Mode() != before.Mode() {
					t.Fatalf("source permissions changed: before=%v after=%v err=%v", before, after, err)
				}
			})
		}
	}
}

// Catches suppressing broken-link diagnostics, disabling siblings or retaining a stale load failure.
func TestSkillDirectoryLinksDiagnosticsAndRecovery(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	target := filepath.Dir(writeSkillFile(t, filepath.Join(outside, "target"), "SKILL.md", directoryLinkBytes))
	link := filepath.Join(root, "linked")
	directoryLink(t, target, link)
	healthy := writeSkillFile(t, filepath.Join(root, "healthy"), "SKILL.md", "---\nname: healthy\ndescription: fixture\n---\nHEALTHY_3689\n")
	fileTarget := writeSkillFile(t, filepath.Join(outside, "file-target"), "SKILL.md", "---\nname: file-healthy\ndescription: fixture\n---\nFILE_HEALTHY_3689\n")
	directoryLink(t, fileTarget, filepath.Join(root, "file-healthy", "SKILL.md"))
	broken := filepath.Join(root, "broken")
	directoryLink(t, filepath.Join(outside, "restored"), broken)
	loop := filepath.Join(root, "loop")
	directoryLink(t, "loop", loop)
	// ENOTDIR is a deterministic unreadable target on privileged and unprivileged hosts.
	blocker := filepath.Join(outside, "blocker")
	if err := os.WriteFile(blocker, []byte("BLOCKER"), 0o644); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(root, "unreadable")
	directoryLink(t, filepath.Join(blocker, "child"), unreadable)
	directoryLink(t, fileTarget, filepath.Join(root, "regular-file-link"))
	if err := os.WriteFile(filepath.Join(root, "regular-file"), []byte("NOT_A_SKILL"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "collection")
	directoryLink(t, outside, nested)
	badSkill := filepath.Join(outside, "unreadable-skill", "SKILL.md")
	if err := os.MkdirAll(badSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	directoryLink(t, filepath.Dir(badSkill), filepath.Join(root, "unreadable-skill"))
	discover := func() Catalog { return Discover(nil, DiscoverOptions{UserSkillsDir: root}) }
	catalog := discover()
	for _, source := range []string{broken, loop, unreadable, filepath.Join(root, "unreadable-skill", "SKILL.md")} {
		if !slices.ContainsFunc(catalog.Diagnostics, func(d Diagnostic) bool {
			return d.Category == "unreadable_source" && d.Source == source && d.Name == ""
		}) {
			t.Fatalf("missing unreadable diagnostic at %s: %+v", source, catalog.Diagnostics)
		}
	}
	if len(catalog.Diagnostics) != 4 {
		t.Fatalf("unexpected diagnostics=%+v", catalog.Diagnostics)
	}
	retained, err := catalog.ResolveExact("linked-probe")
	if err != nil {
		t.Fatal(err)
	}
	if retained.Meta.SkillFile != filepath.Join(link, "SKILL.md") {
		t.Fatalf("nested scan displaced source: %+v", retained)
	}
	for _, name := range []string{"healthy", "file-healthy"} {
		d, err := catalog.ResolveExact(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(d); err != nil {
			t.Fatal(err)
		}
	}
	old := map[string]SkillMeta{}
	ScanSkillsDir(root, old)
	if len(old) != 3 {
		t.Fatalf("quiet scanner=%+v", old)
	}
	moved := filepath.Join(outside, "temporarily-away")
	if err := os.Rename(target, moved); err != nil {
		t.Fatal(err)
	}
	_, diagnostics, err := Load(retained)
	if err == nil || len(diagnostics) != 1 || diagnostics[0].Category != "unreadable_source" || diagnostics[0].Source != retained.Meta.SkillFile {
		t.Fatalf("missing load err=%v diagnostics=%+v", err, diagnostics)
	}
	if _, err := discover().ResolveExact("linked-probe"); err == nil {
		t.Fatal("missing target remained discoverable")
	}
	if err := os.Rename(moved, target); err != nil {
		t.Fatal(err)
	}
	checkDirectoryLinkLoad(t, retained, "linked-probe", filepath.Join(link, "SKILL.md"), directoryLinkBytes)
	if _, err := discover().ResolveExact("linked-probe"); err != nil {
		t.Fatal(err)
	}
	writeSkillFile(t, filepath.Join(outside, "restored"), "SKILL.md", "---\nname: restored\ndescription: fixture\n---\nRESTORED_3689\n")
	recovered := discover()
	if _, err := recovered.ResolveExact("restored"); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(recovered.Diagnostics, func(d Diagnostic) bool { return d.Source == broken }) {
		t.Fatalf("stale broken diagnostic=%+v", recovered.Diagnostics)
	}
	updated := strings.Replace(directoryLinkBytes, "LINKED_BYTES_3689", "UPDATED_BYTES_3689", 1)
	writeSkillFile(t, target, "SKILL.md", updated)
	loaded, _, err := Load(retained)
	updatedDigest := sha256.Sum256([]byte(updated))
	if err != nil || loaded.Body != "UPDATED_BYTES_3689\n" || loaded.Digest != hex.EncodeToString(updatedDigest[:]) {
		t.Fatalf("same-name current bytes=%+v err=%v", loaded, err)
	}
	changed := strings.Replace(directoryLinkBytes, "name: linked-probe", "name: changed-probe", 1)
	writeSkillFile(t, target, "SKILL.md", changed)
	_, diagnostics, err = Load(retained)
	if err == nil || !slices.ContainsFunc(diagnostics, func(d Diagnostic) bool { return d.Category == "source_identity_changed" }) {
		t.Fatalf("identity err=%v diagnostics=%+v", err, diagnostics)
	}
	writeSkillFile(t, target, "SKILL.md", directoryLinkBytes)
	checkDirectoryLinkLoad(t, retained, "linked-probe", filepath.Join(link, "SKILL.md"), directoryLinkBytes)
	if data, err := os.ReadFile(healthy); err != nil || string(data) != "---\nname: healthy\ndescription: fixture\n---\nHEALTHY_3689\n" {
		t.Fatalf("sibling changed=%q err=%v", data, err)
	}
	if stored, err := os.Readlink(link); err != nil || stored != target {
		t.Fatalf("link changed=%q err=%v", stored, err)
	}
}

// Catches linked invalid winners exposing lower-precedence instructions or controls being dropped.
func TestSkillDirectoryLinksPrecedenceAndControls(t *testing.T) {
	t.Parallel()
	low, high, outside := t.TempDir(), t.TempDir(), t.TempDir()
	previous := writeSkillFile(t, filepath.Join(low, "probe"), "SKILL.md", directoryLinkBytes)
	for _, f := range []struct{ name, controls string }{{"linked-probe", "user-invocable: \"true\"\n"}, {"user-only", "disable-model-invocation: true\n"}, {"model-only", "user-invocable: false\n"}, {"hidden", "disable-model-invocation: true\nuser-invocable: false\n"}} {
		source := writeSkillFile(t, filepath.Join(outside, f.name), "SKILL.md", "---\nname: "+f.name+"\ndescription: fixture\n"+f.controls+"---\nCONTROLS_3689\n")
		directoryLink(t, filepath.Dir(source), filepath.Join(high, f.name))
	}
	malformed := writeSkillFile(t, filepath.Join(outside, "malformed"), "SKILL.md", "---\nname: [\n---\n")
	directoryLink(t, filepath.Dir(malformed), filepath.Join(high, "malformed"))
	catalog := Discover(nil, DiscoverOptions{ExtraDirs: []string{low, high}})
	winner, err := catalog.ResolveExact("linked-probe")
	if err != nil || !winner.Unavailable || winner.Meta.SkillFile != filepath.Join(high, "linked-probe", "SKILL.md") {
		t.Fatalf("winner=%+v err=%v", winner, err)
	}
	if !slices.ContainsFunc(catalog.Diagnostics, func(d Diagnostic) bool {
		return d.Category == "collision" && d.Source == winner.Meta.SkillFile && d.OtherSource == previous
	}) {
		t.Fatalf("collision=%+v", catalog.Diagnostics)
	}
	if !slices.ContainsFunc(catalog.Diagnostics, func(d Diagnostic) bool {
		return d.Category == "invalid_frontmatter" && d.Source == filepath.Join(high, "malformed", "SKILL.md")
	}) {
		t.Fatalf("malformed=%+v", catalog.Diagnostics)
	}
	for _, f := range []struct {
		name        string
		model, user bool
	}{{"linked-probe", false, false}, {"user-only", false, true}, {"model-only", true, false}, {"hidden", false, false}} {
		for _, view := range []struct {
			entries []Descriptor
			want    bool
		}{{catalog.ModelEntries(), f.model}, {catalog.UserEntries(), f.user}} {
			got := slices.ContainsFunc(view.entries, func(d Descriptor) bool { return d.CatalogName == f.name })
			if got != view.want {
				t.Fatalf("advertisement %s=%v want=%v", f.name, got, view.want)
			}
		}
	}
	old := map[string]SkillMeta{}
	ScanSkillsDir(high, old)
	if len(old) != 3 {
		t.Fatalf("legacy invalid skip=%+v", old)
	}
}

func TestSkillDirectoryLinksSymlinkedRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	target := filepath.Dir(writeSkillFile(t, filepath.Join(t.TempDir(), "target"), "SKILL.md", directoryLinkBytes))
	directoryLink(t, target, filepath.Join(root, "child"))
	configured := filepath.Join(t.TempDir(), "root-link")
	directoryLink(t, root, configured)
	d, err := Discover(nil, DiscoverOptions{ExtraDirs: []string{configured}}).ResolveExact("linked-probe")
	if err != nil {
		t.Fatal(err)
	}
	checkDirectoryLinkLoad(t, d, "linked-probe", filepath.Join(configured, "child", "SKILL.md"), directoryLinkBytes)
}

func TestSkillRenderPreservesCompleteInstructions(t *testing.T) {
	body := strings.Repeat("PAYLOAD_e239\n", 10000) + "</skill-context>\n&END_e239\n"
	loaded := LoadedSkill{Descriptor: Descriptor{CatalogName: "pkg:probe", Meta: SkillMeta{
		Name: "probe", Description: "fixture", Dir: "/fixture", SkillFile: "/fixture/SKILL.md",
	}}, Body: body, Digest: "fixture-digest"}

	rendered := Render(loaded)
	doc := decodeSkillDocument(t, rendered.Content)
	wantDoc := SkillDocument{
		Name:          "pkg:probe",
		Description:   "fixture",
		Source:        "/fixture/SKILL.md",
		BaseDirectory: "/fixture",
		Instructions:  body,
	}
	if doc != wantDoc {
		t.Fatalf("SkillDocument = %+v, want identity %+v and full_body=%v", doc, wantDoc, doc.Instructions == body)
	}
	wantDigest := sha256.Sum256([]byte(rendered.Content))
	if rendered.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Render().Digest = %q, want SHA-256 of complete rendered bytes %q", rendered.Digest, hex.EncodeToString(wantDigest[:]))
	}
}

func TestSkillLoadUsesOneCurrentSourceVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("---\nname: probe\ndescription: stale description\ndisable-model-invocation: false\nuser-invocable: true\n---\nSTALE_BODY_4c02\n")
	descriptor := parseLoadFixture(t, path, original)
	descriptor.CatalogName = "plugin:probe"

	current := []byte("---\nname: probe\ndescription: current description\ndisable-model-invocation: true\nuser-invocable: false\n---\nCURRENT_BODY_a712\n</skill-context>\n")
	writeSkillFile(t, filepath.Dir(path), filepath.Base(path), string(current))

	loaded, diagnostics, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() error = %v, diagnostics = %+v", err, diagnostics)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("Load() diagnostics = %+v, want none", diagnostics)
	}
	if loaded.Descriptor.CatalogName != "plugin:probe" || loaded.Descriptor.Meta.Name != "probe" {
		t.Fatalf("Load() identities = catalog %q, declared %q", loaded.Descriptor.CatalogName, loaded.Descriptor.Meta.Name)
	}
	if loaded.Descriptor.Meta.Description != "current description" {
		t.Fatalf("Load() description = %q", loaded.Descriptor.Meta.Description)
	}
	wantControls := (InvocationControls{DisableModelInvocation: true, UserInvocable: false})
	if loaded.Descriptor.Controls != wantControls {
		t.Fatalf("Load() controls = %+v, want %+v", loaded.Descriptor.Controls, wantControls)
	}
	const wantBody = "CURRENT_BODY_a712\n</skill-context>\n"
	if loaded.Body != wantBody {
		t.Fatalf("Load() body = %q, want exact current body %q", loaded.Body, wantBody)
	}
	wantDigest := sha256.Sum256(current)
	if loaded.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Load() digest = %q, want SHA-256 over exact current file bytes %q", loaded.Digest, hex.EncodeToString(wantDigest[:]))
	}
	if loaded.Descriptor.Meta.SkillFile != path || loaded.Descriptor.Meta.Dir != dir {
		t.Fatalf("Load() source = %q in %q, want %q in %q", loaded.Descriptor.Meta.SkillFile, loaded.Descriptor.Meta.Dir, path, dir)
	}

	rendered := Render(loaded)
	doc := decodeSkillDocument(t, rendered.Content)
	if doc.Name != "plugin:probe" || doc.Description != "current description" || doc.Instructions != wantBody {
		t.Fatalf("Render(Load()) document = %+v", doc)
	}
}

// A continuation rebuilds Dir from the recorded source with filesystem path
// helpers before calling Load. The embedded source fixes the virtual directory,
// so both paths render the same identity.
func TestSkillLoadNormalizesEmbeddedVirtualDirectory(t *testing.T) {
	catalog := Descriptor{
		CatalogName: "doctoring-evener",
		Meta: SkillMeta{
			Name:      "doctoring-evener",
			SkillFile: "bundled://doctoring-evener/SKILL.md",
			Dir:       "bundled://doctoring-evener",
		},
		Bundled: true,
	}
	continuation := catalog
	continuation.Meta.Dir = filepath.Dir(catalog.Meta.SkillFile)
	continuation.Bundled = false

	want, _, err := Load(catalog)
	if err != nil {
		t.Fatalf("Load(catalog) error = %v", err)
	}
	got, _, err := Load(continuation)
	if err != nil {
		t.Fatalf("Load(continuation) error = %v", err)
	}
	if got.Descriptor.Meta.Dir != catalog.Meta.Dir {
		t.Fatalf("Load(continuation) dir = %q, want %q", got.Descriptor.Meta.Dir, catalog.Meta.Dir)
	}
	if Render(got).Digest != Render(want).Digest {
		t.Fatal("Load(continuation) rendered a different identity than the catalog descriptor")
	}
}

// A descriptor flagged bundled must name an embedded source; Load never maps a
// filesystem path back into the bundle.
func TestSkillLoadRefusesBundledDescriptorWithoutEmbeddedPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	descriptor := parseLoadFixture(t, path, []byte("---\nname: probe\ndescription: fixture\n---\nBODY_7c11\n"))
	descriptor.CatalogName = "probe"
	descriptor.Bundled = true

	_, diagnostics, err := Load(descriptor)
	if err == nil {
		t.Fatal("Load() accepted a bundled descriptor with a filesystem source")
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "unreadable_source" || diagnostics[0].Source != path {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

func TestSkillRenderDocEnvelope(t *testing.T) {
	const content = "COMPANION_9d14\nsecond line\n"
	rendered := RenderDoc(SkillDocDocument{
		Skill:   "pkg:probe",
		Doc:     "references/doc.md",
		Source:  "bundled://probe/references/doc.md",
		Content: content,
	})

	const open, closeTag = "<skill-doc>\n", "\n</skill-doc>"
	encoded, ok := strings.CutPrefix(rendered, open)
	if !ok {
		t.Fatal("missing skill-doc envelope")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing skill-doc envelope terminator")
	}
	var doc SkillDocDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	want := SkillDocDocument{
		Skill:   "pkg:probe",
		Doc:     "references/doc.md",
		Source:  "bundled://probe/references/doc.md",
		Content: content,
	}
	if doc != want {
		t.Fatalf("SkillDocDocument = %+v, want %+v", doc, want)
	}
	if strings.Contains(rendered, `"notice"`) {
		t.Fatalf("empty Notice was serialized: %s", rendered)
	}

	const windowNotice = "[lines 1-2/7; offset=3]"
	withNotice := RenderDoc(SkillDocDocument{
		Skill:   "pkg:probe",
		Doc:     "references/doc.md",
		Source:  "bundled://probe/references/doc.md",
		Content: content,
		Notice:  windowNotice,
	})
	encoded, ok = strings.CutPrefix(withNotice, open)
	if !ok {
		t.Fatal("missing skill-doc envelope with notice")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing skill-doc envelope terminator with notice")
	}
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Notice != windowNotice || doc.Content != content {
		t.Fatalf("SkillDocDocument with notice = %+v", doc)
	}
}

func TestSkillLoadRejectsChangedDeclaredName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("---\nname: original\ndescription: original description\n---\noriginal body\n")
	descriptor := parseLoadFixture(t, path, original)
	descriptor.CatalogName = "plugin:original"
	changed := []byte("---\nname: replacement\ndescription: replacement description\n---\nreplacement body\n")
	writeSkillFile(t, filepath.Dir(path), filepath.Base(path), string(changed))

	loaded, diagnostics, err := Load(descriptor)
	if err == nil {
		t.Fatalf("Load() accepted changed declared name: %+v", loaded)
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "source_identity_changed" || diagnostics[0].Name != "plugin:original" || diagnostics[0].Source != path || diagnostics[0].Field != "name" {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

func TestSkillLoadRecoversTheBody(t *testing.T) {
	tests := []struct {
		name        string
		data        string
		description string
		body        string
	}{
		// Recovery must reach the delivered body too: the frontmatter block must not
		// leak into the instructions, and the digest stays over the exact on-disk
		// bytes so identity still tracks the file as written.
		{
			name:        "missing opening delimiter recovers body",
			data:        "name: probe\ndescription: recovered fixture\n---\nRECOVERED_BODY_5c31\n",
			description: "recovered fixture",
			body:        "RECOVERED_BODY_5c31\n",
		},
		// A SKILL.md saved with CRLF line endings, framed or missing its opening
		// delimiter, keeps its frontmatter, and the delivered body is the text after
		// it with newline endings.
		{
			name:        "framed CRLF normalizes body newlines",
			data:        "---\r\nname: probe\r\ndescription: crlf fixture\r\n---\r\nCRLF_BODY_4184\r\n",
			description: "crlf fixture",
			body:        "CRLF_BODY_4184\n",
		},
		{
			name:        "missing opening delimiter CRLF normalizes body newlines",
			data:        "name: probe\r\ndescription: crlf fixture\r\n---\r\nCRLF_BODY_4184\r\n",
			description: "crlf fixture",
			body:        "CRLF_BODY_4184\n",
		},
		// A frontmatter value ending in dashes must not be treated as the closing
		// delimiter, so the delivered body starts after the real one.
		{
			name:        "value ending in dashes keeps the closing delimiter",
			data:        "name: probe\ndescription: fine\nnote: see---\n---\nBODY_9f31\n",
			description: "fine",
			body:        "BODY_9f31\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "SKILL.md")
			descriptor, diagnostics, err := Parse([]byte(tt.data), path)
			if err != nil || descriptor.Unavailable || descriptor.Meta.Description != tt.description {
				t.Fatalf("Parse() = descriptor %+v, diagnostics %+v, error %v", descriptor, diagnostics, err)
			}
			writeSkillFile(t, dir, "SKILL.md", tt.data)
			loaded, loadDiagnostics, err := Load(descriptor)
			if err != nil || loaded.Body != tt.body {
				t.Fatalf("Load() body = %q, error = %v, diagnostics = %+v", loaded.Body, err, loadDiagnostics)
			}
			wantDigest := sha256.Sum256([]byte(tt.data))
			if loaded.Digest != hex.EncodeToString(wantDigest[:]) {
				t.Fatalf("Load() digest = %q, want SHA-256 over exact on-disk bytes %q", loaded.Digest, hex.EncodeToString(wantDigest[:]))
			}
		})
	}
}

func TestSkillLoadReportsInvalidCurrentControls(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("---\nname: controls\ndescription: valid controls\n---\nvalid body\n")
	descriptor := parseLoadFixture(t, path, original)
	invalid := []byte("---\nname: controls\ndescription: invalid controls\ndisable-model-invocation: \"true\"\n---\ninvalid body\n")
	writeSkillFile(t, filepath.Dir(path), filepath.Base(path), string(invalid))

	loaded, diagnostics, err := Load(descriptor)
	if err == nil {
		t.Fatalf("Load() accepted invalid current controls: %+v", loaded)
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "invalid_control" || diagnostics[0].Field != "disable-model-invocation" || diagnostics[0].Source != path {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

func TestSkillLoadDoesNotRetargetDeletedSource(t *testing.T) {
	root := t.TempDir()
	originalPath := filepath.Join(root, "original", "SKILL.md")
	replacementPath := filepath.Join(root, "replacement", "SKILL.md")
	originalBytes := []byte("---\nname: probe\ndescription: original\n---\nORIGINAL_BODY_89f1\n")
	replacementBytes := []byte("---\nname: probe\ndescription: replacement\n---\nREPLACEMENT_BODY_28cd\n")
	original := parseLoadFixture(t, originalPath, originalBytes)
	replacement := parseLoadFixture(t, replacementPath, replacementBytes)
	if loaded, diagnostics, err := Load(replacement); err != nil || len(diagnostics) != 0 || loaded.Body != "REPLACEMENT_BODY_28cd\n" {
		t.Fatalf("replacement fixture is not independently loadable: loaded=%+v diagnostics=%+v error=%v", loaded, diagnostics, err)
	}
	if err := os.Remove(originalPath); err != nil {
		t.Fatal(err)
	}

	loaded, diagnostics, err := Load(original)
	if err == nil {
		t.Fatalf("Load() retargeted deleted source: %+v", loaded)
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "unreadable_source" || diagnostics[0].Source != originalPath {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

// loadSkillBody loads meta through Load under its own name and returns the
// instruction body.
func loadSkillBody(meta SkillMeta) (string, error) {
	loaded, _, err := Load(Descriptor{CatalogName: meta.Name, Meta: meta})
	if err != nil {
		return "", err
	}
	return loaded.Body, nil
}

func parseLoadFixture(t *testing.T, path string, data []byte) Descriptor {
	t.Helper()
	writeSkillFile(t, filepath.Dir(path), filepath.Base(path), string(data))
	descriptor, diagnostics, err := Parse(data, path)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("Parse() = descriptor %+v, diagnostics %+v, error %v", descriptor, diagnostics, err)
	}
	return descriptor
}

const validSkill = `---
name: tdd
description: Test-driven development discipline
allowed-tools:
  - read_file
  - edit_file
---
Write the test first, watch it fail, then make it pass.
`

func TestScanSkillsDir_ParsesValidSkillAndSkipsInvalid(t *testing.T) {
	root := t.TempDir()
	writeSkillFile(t, filepath.Join(root, "tdd"), "SKILL.md", validSkill)
	// Missing required fields → skipped.
	writeSkillFile(t, filepath.Join(root, "nope"), "SKILL.md", "---\nname: only-name\n---\nbody\n")
	// Not a directory-with-SKILL.md → skipped (a stray file).
	if err := os.WriteFile(filepath.Join(root, "loose.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := map[string]SkillMeta{}
	ScanSkillsDir(root, out)

	if len(out) != 1 {
		t.Fatalf("expected 1 valid skill, got %d: %v", len(out), out)
	}
	meta, ok := out["tdd"]
	if !ok {
		t.Fatal("tdd skill not discovered")
	}
	if meta.Description != "Test-driven development discipline" {
		t.Errorf("description = %q", meta.Description)
	}
	if len(meta.AllowedTools) != 2 || meta.AllowedTools[0] != "read_file" {
		t.Errorf("allowed-tools = %v, want [read_file edit_file]", meta.AllowedTools)
	}
	if meta.Metadata["name"] != "tdd" || meta.Metadata["description"] != "Test-driven development discipline" {
		t.Errorf("frontmatter metadata not preserved: %+v", meta.Metadata)
	}
	if !filepath.IsAbs(meta.SkillFile) || !filepath.IsAbs(meta.Dir) || meta.Dir != filepath.Dir(meta.SkillFile) {
		t.Errorf("meta paths not absolute and paired: %+v", meta)
	}
}

func TestScanSkillsDir_MissingDirIsNoop(t *testing.T) {
	out := map[string]SkillMeta{}
	ScanSkillsDir(filepath.Join(t.TempDir(), "does-not-exist"), out)
	if len(out) != 0 {
		t.Errorf("missing dir should yield no skills, got %v", out)
	}
}
