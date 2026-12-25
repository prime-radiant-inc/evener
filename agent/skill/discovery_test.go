package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/internal/bundled"
)

func portableWriteSkill(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPortableProjectDirectory(t *testing.T) {
	// The project root is what discovery resolves before it scans.
	root := fixtureRoot(t)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := portableWriteSkill(t, filepath.Join(root, ".agents", "skills"), "probe", "---\nname: probe\ndescription: fixture\n---\nPORTABLE_31ac\n")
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
		want := portableWriteSkill(t, dir, "fixture", "---\nname: "+name+"\ndescription: fixture\n---\nPRECEDENCE_1\n")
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
	bare := portableWriteSkill(t, extra2, "qualified", "---\nname: plug:probe\ndescription: fixture\n---\nQUALIFIED_1\n")
	winner := portableWriteSkill(t, filepath.Join(plug, "skills"), "probe", "---\nname: probe\ndescription: fixture\nuser-invocable: \"true\"\n---\nINVALID_1\n")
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
		return portableWriteSkill(t, dir, name, strings.ReplaceAll(doc, "%s", name))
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
	portableWriteSkill(t, filepath.Join(process, "skills"), "probe", "---\nname: probe\ndescription: fixture\n---\nbody\n")
	portableWriteSkill(t, filepath.Join(process, blank, "skills"), "probe", "---\nname: probe\ndescription: fixture\n---\nbody\n")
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
	greet := portableWriteSkill(t, filepath.Join(root, "skills"), "greet", "---\nname: greet\ndescription: fixture\n---\nGREET_1\n")
	deploy := portableWriteSkill(t, filepath.Join(root, "skills"), "deploy", "---\nname: deploy\ndescription: fixture\n---\nDEPLOY_1\n")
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
	want := portableWriteSkill(t, extra, "doctoring-evener", "---\nname: doctoring-evener\ndescription: project override\n---\nOVERRIDE_d81f\n")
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
	portableWriteSkill(t, low, "probe", "---\nname: probe\ndescription: fixture\n---\nLOW_1\n")
	want := portableWriteSkill(t, high, "probe", "---\nname: probe\ndescription: fixture\ndisable-model-invocation: \"false\"\n---\nHIGH_1\n")
	malformed := portableWriteSkill(t, high, "malformed", "---\nname: [\n---\n")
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
		portableWriteSkill(t, dir, f.name, "---\nname: "+f.name+"\ndescription: fixture\n"+f.controls+"---\nVIEW_1\n")
	}
	for _, root := range []string{one, two} {
		portableWriteSkill(t, filepath.Join(root, "skills"), "probe", "---\nname: probe\ndescription: fixture\n---\nRESOLVE_1\n")
	}
	portableWriteSkill(t, filepath.Join(one, "skills"), "unique", "---\nname: unique\ndescription: fixture\n---\nUNIQUE_1\n")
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
	portableWriteSkill(t, dir, "probe", "---\nname: probe\ndescription: fixture\n---\nEXACT_1\n")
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
	portableWriteSkill(t, dir, "numeric", "---\nname: numeric\ndescription: fixture\nmetadata:\n  1:\n    - ORIGINAL\n    - true: [ORIGINAL]\n---\nBODY\n")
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
