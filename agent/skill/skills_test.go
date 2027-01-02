package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/internal/testfs"
)

func TestIsSlashAddressableName(t *testing.T) {
	long := make([]byte, 128)
	for i := range long {
		long[i] = 'a'
	}
	tooLong := append(append([]byte{}, long...), 'a')
	cases := []struct {
		name string
		want bool
	}{
		{"a", true},
		{"skill-2_name", true},
		{"plugin:skill", true},
		{string(long), true},
		{"", false},
		{"-skill", false},
		{"_skill", true},
		{"plugin:one:skill", false},
		{"skill name", false},
		{"Skill", true},
		{string(tooLong), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSlashAddressableName(tc.name); got != tc.want {
				t.Fatalf("IsSlashAddressableName(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestSessionAvailability(t *testing.T) {
	t.Parallel()
	available := SessionAvailability{MemorySaveAvailable: true}
	unavailable := SessionAvailability{}
	if !available.SkillAvailable(GardeningMemorySkillName) {
		t.Fatal("memory-capable session must be offered gardening-memory")
	}
	if unavailable.SkillAvailable(GardeningMemorySkillName) {
		t.Fatal("session without save tools must not be offered gardening-memory")
	}
	for _, name := range []string{"plain", "doctoring-evener", "plugin:skill", BuildingJSWorkbenchesSkillName} {
		if !unavailable.SkillAvailable(name) {
			t.Fatalf("session availability narrowed unrelated skill %q", name)
		}
	}

	for _, tc := range []struct {
		name      string
		available SessionAvailability
	}{
		{"building-html-apps", SessionAvailability{DisplayHTMLAvailable: true}},
		{RunningJobsSkillName, SessionAvailability{RunningJobsAvailable: true}},
		{UsingWorktreesSkillName, SessionAvailability{WorktreeAvailable: true}},
		{ReadingTranscriptsSkillName, SessionAvailability{TranscriptsAvailable: true}},
		{UsingCodeModeSkillName, SessionAvailability{CodeModeAvailable: true}},
		{WritingCodeWorkflowsSkillName, SessionAvailability{CodeModeAvailable: true}},
	} {
		if !tc.available.SkillAvailable(tc.name) {
			t.Fatalf("capable session must be offered %q", tc.name)
		}
		if unavailable.SkillAvailable(tc.name) {
			t.Fatalf("session without capability must not be offered %q", tc.name)
		}
		if available.SkillAvailable(tc.name) {
			t.Fatalf("MemorySaveAvailable must not unlock %q", tc.name)
		}
	}
	for _, name := range []string{UsingCodeModeSkillName, WritingCodeWorkflowsSkillName} {
		if !unavailable.DescriptorAvailable(Descriptor{CatalogName: name, Bundled: false}) {
			t.Fatalf("non-bundled override %q must stay available without CodeModeAvailable", name)
		}
		if unavailable.DescriptorAvailable(Descriptor{CatalogName: name, Bundled: true}) {
			t.Fatalf("bundled %q must stay hidden without CodeModeAvailable", name)
		}
	}
}

func TestIsAutoDisclosedGuideSkill(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		RunningJobsSkillName,
		UsingWorktreesSkillName,
		ReadingTranscriptsSkillName,
		UsingCodeModeSkillName,
		WritingCodeWorkflowsSkillName,
	} {
		if !IsAutoDisclosedGuideSkill(Descriptor{CatalogName: name, Bundled: true}) {
			t.Fatalf("IsAutoDisclosedGuideSkill(bundled %q) = false, want true", name)
		}
		if IsAutoDisclosedGuideSkill(Descriptor{CatalogName: name, Bundled: false}) {
			t.Fatalf("IsAutoDisclosedGuideSkill(non-bundled override %q) = true, want false", name)
		}
	}
	for _, name := range []string{GardeningMemorySkillName, BuildingJSWorkbenchesSkillName, "doctoring-evener", "custom-skill"} {
		if IsAutoDisclosedGuideSkill(Descriptor{CatalogName: name, Bundled: true}) {
			t.Fatalf("IsAutoDisclosedGuideSkill(bundled %q) = true, want false", name)
		}
	}

	t.Run("discover_marks_only_bundled_source", func(t *testing.T) {
		t.Parallel()
		projectDir := t.TempDir()
		userDir := t.TempDir()
		for _, spec := range []struct{ root, name string }{
			{filepath.Join(projectDir, ".agents", "skills"), UsingWorktreesSkillName},
			{userDir, RunningJobsSkillName},
		} {
			path := writeSkillFile(t, filepath.Join(spec.root, spec.name), "SKILL.md", "---\nname: "+spec.name+"\ndescription: Override\n---\nBody.\n")
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cat := Discover(execenv.NewLocalExecutionEnvironment(projectDir), DiscoverOptions{UserSkillsDir: userDir})
		for _, overridden := range []string{UsingWorktreesSkillName, RunningJobsSkillName} {
			if d, ok := cat.Entries[overridden]; !ok || d.Bundled || IsAutoDisclosedGuideSkill(d) {
				t.Fatalf("overridden %q = %+v (ok=%v), want Bundled=false and not auto-disclosed", overridden, d, ok)
			}
		}
		if d, ok := cat.Entries[ReadingTranscriptsSkillName]; !ok || !d.Bundled || !IsAutoDisclosedGuideSkill(d) {
			t.Fatalf("bundled %q = %+v (ok=%v), want Bundled=true and auto-disclosed", ReadingTranscriptsSkillName, d, ok)
		}
	})
}

func TestUserEntriesForSession(t *testing.T) {
	t.Parallel()
	catalog := Catalog{Entries: map[string]Descriptor{
		"alpha":                  {CatalogName: "alpha", Controls: InvocationControls{UserInvocable: true}},
		GardeningMemorySkillName: {CatalogName: GardeningMemorySkillName, Controls: InvocationControls{UserInvocable: true}},
		"zeta":                   {CatalogName: "zeta", Controls: InvocationControls{UserInvocable: true}},
	}}
	names := func(entries []Descriptor) []string {
		out := make([]string, 0, len(entries))
		for _, entry := range entries {
			out = append(out, entry.CatalogName)
		}
		return out
	}
	if got := names(catalog.UserEntriesForSession(SessionAvailability{})); !slices.Equal(got, []string{"alpha", "zeta"}) {
		t.Fatalf("without save tools = %v, want canonical order without gardening-memory", got)
	}
	if got := names(catalog.UserEntriesForSession(SessionAvailability{MemorySaveAvailable: true})); !slices.Equal(got, []string{"alpha", GardeningMemorySkillName, "zeta"}) {
		t.Fatalf("with save tools = %v, want every user entry in canonical order", got)
	}
}

func TestSkillDescriptionRecovery(t *testing.T) {
	for _, name := range []string{"local-dev", "sen"} {
		for _, framing := range []string{"LF", "CRLF", "BOM"} {
			t.Run(name+"/"+framing, func(t *testing.T) {
				description := "LEGACY (previous assistant): use " + name + " for this fixture"
				data := "---\nname: " + name + "\ndescription: " + description + "\nuser-invocable: false\ndisable-model-invocation: true\n---\nBODY_472\n"
				switch framing {
				case "CRLF":
					data = strings.ReplaceAll(data, "\n", "\r\n")
				case "BOM":
					data = "\ufeff" + data
				}
				path := filepath.Join(t.TempDir(), "SKILL.md")
				d, diagnostics, err := Parse([]byte(data), path)
				if err != nil || d.Unavailable {
					t.Fatalf("Parse unavailable=%v err=%v diagnostics=%+v", d.Unavailable, err, diagnostics)
				}
				if d.CatalogName != name || d.Meta.Name != name || d.Meta.SkillFile != path || d.Meta.Description != description {
					t.Fatalf("identity or description changed: %+v", d)
				}
				if d.Controls.UserInvocable || !d.Controls.DisableModelInvocation {
					t.Fatalf("controls changed: %+v", d.Controls)
				}
				if len(diagnostics) != 1 || diagnostics[0].Category != "unquoted_description" || diagnostics[0].Field != "description" || diagnostics[0].Name != name || diagnostics[0].Source != path {
					t.Fatalf("recovery diagnostic=%+v", diagnostics)
				}
			})
		}
	}
}

func TestSkillDescriptionSyntax(t *testing.T) {
	tests := []struct {
		name, block, description string
		recovered, invalid       bool
	}{
		{name: "plain", block: "description: plain prose", description: "plain prose"},
		{name: "quoted", block: "description: 'prose: quoted'", description: "prose: quoted"},
		{name: "double quoted", block: "description: \"prose: quoted\"", description: "prose: quoted"},
		{name: "literal", block: "description: |\n  prose: literal", description: "prose: literal\n"},
		{name: "folded", block: "description: >-\n  prose: folded\n  continuation", description: "prose: folded continuation"},
		{name: "valid comment", block: "description: plain # prose: comment", description: "plain"},
		{name: "valid nested", block: "description: plain\nmetadata:\n  description: nested\n  list: [one, two]", description: "plain"},
		{name: "comment", block: "description: prose: recovered # comment: ignored", description: "prose: recovered", recovered: true},
		{name: "hash", block: "description: prose: issue#12", description: "prose: issue#12", recovered: true},
		{name: "embedded quotes", block: "description: prose: use \"quoted\" and 'single'", description: "prose: use \"quoted\" and 'single'", recovered: true},
		{name: "terminal document end", block: "description: prose: recovered\n...\n# final comment", description: "prose: recovered", recovered: true},
		{name: "unclosed quote", block: "description: \"prose: broken", invalid: true},
		{name: "unclosed single quote", block: "description: 'prose: broken", invalid: true},
		{name: "sequence", block: "description: [prose: broken", invalid: true},
		{name: "mapping", block: "description: {prose: broken", invalid: true},
		{name: "tag", block: "description: !!str prose: broken", invalid: true},
		{name: "anchor", block: "description: &anchor prose: broken", invalid: true},
		{name: "alias", block: "description: *alias prose: broken", invalid: true},
		{name: "block indicator", block: "description: | prose: broken", invalid: true},
		{name: "duplicate description", block: "description: prose: broken\ndescription: other", invalid: true},
		{name: "duplicate control", block: "description: prose: broken\nuser-invocable: false\nuser-invocable: true", invalid: true},
		{name: "nested description", block: "description: valid\nmetadata:\n  description: prose: broken", invalid: true},
		{name: "continuation", block: "description: prose: broken\n  continuation", invalid: true},
		{name: "continuation after comment", block: "description: prose: broken\n# comment\n\n  continuation", invalid: true},
		{name: "unrelated YAML", block: "description: prose: broken\nother: [", invalid: true},
		{name: "invalid encoding", block: "description: prose: \xff", invalid: true},
		{name: "control character", block: "description: prose: \x00", invalid: true},
		{name: "unicode line break", block: "description: prose: first\u2028  continuation", invalid: true},
		{name: "invalid boolean", block: "description: prose: broken\nuser-invocable: 'false'", invalid: true},
		{name: "invalid model boolean", block: "description: prose: broken\ndisable-model-invocation: 'true'", invalid: true},
		{name: "trailing control", block: "description: prose: broken\n...\nuser-invocable: false", invalid: true},
		{name: "trailing garbage", block: "description: prose: broken\n...\n[", invalid: true},
		{name: "second document", block: "description: prose: broken\n...\n--- # another document\nuser-invocable: false", invalid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := []byte("---\nname: fixture\n" + tt.block + "\n---\nBODY_472\n")
			d, diagnostics, err := Parse(data, filepath.Join(t.TempDir(), "SKILL.md"))
			if tt.invalid {
				if err == nil || !d.Unavailable {
					t.Fatalf("invalid source accepted: %+v err=%v", d, err)
				}
				return
			}
			if err != nil || d.Unavailable || d.Meta.Description != tt.description {
				t.Fatalf("description=%q want=%q unavailable=%v err=%v", d.Meta.Description, tt.description, d.Unavailable, err)
			}
			recovered := slices.ContainsFunc(diagnostics, func(d Diagnostic) bool { return d.Category == "unquoted_description" })
			if recovered != tt.recovered {
				t.Fatalf("recovered=%v want=%v diagnostics=%+v", recovered, tt.recovered, diagnostics)
			}
		})
	}
}

func TestSkillDescriptionRecoveryMappingBoundaries(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, block string
		valid       bool
	}{
		{"flow controls", "{\nname: fixture,\ndescription: LEGACY: fixture, user-invocable: false, disable-model-invocation: true\n}", false},
		{"flow invalid control", "{\nname: fixture,\ndescription: LEGACY: fixture, user-invocable: 'false'\n}", false},
		{"flow invalid tools", "{\nname: fixture,\ndescription: LEGACY: fixture, allowed-tools: [true]\n}", false},
		{"nested flow description", "name: fixture\n'description': top-level prose\nmetadata: {\ndescription: LEGACY: nested prose\n}", false},
		{"valid flow controls", "{\nname: fixture,\ndescription: 'LEGACY: fixture', user-invocable: false, disable-model-invocation: true\n}", true},
		{"alias duplicate user control", "name: fixture\ndescription: LEGACY: fixture\nmetadata: &key user-invocable\n*key: 'false'\nuser-invocable: true", false},
		{"alias duplicate model control", "name: fixture\ndescription: LEGACY: fixture\nmetadata: &key disable-model-invocation\n*key: 'true'\ndisable-model-invocation: false", false},
		{"alias duplicate tools", "name: fixture\ndescription: LEGACY: fixture\nmetadata: &key allowed-tools\n*key: [true]\nallowed-tools: [read_file]", false},
		{"anchored duplicate key", "name: fixture\ndescription: LEGACY: fixture\n&key user-invocable: 'false'\n*key: true", false},
		{"nested alias duplicate", "name: fixture\ndescription: LEGACY: fixture\nmetadata:\n  key: &key nested\n  *key: one\n  nested: two", false},
		{"valid alias controls", "name: fixture\ndescription: LEGACY: fixture\nmetadata: {user-key: &user user-invocable, model-key: &model disable-model-invocation}\n*user: false\n*model: true", true},
		{"encoded duplicate control", "name: fixture\ndescription: LEGACY: fixture\n!!binary dXNlci1pbnZvY2FibGU=: 'false'\nuser-invocable: true", false},
		{"encoded alias duplicate control", "name: fixture\ndescription: LEGACY: fixture\nmetadata: &key !!binary dXNlci1pbnZvY2FibGU=\n*key: 'false'\nuser-invocable: true", false},
		{"nested encoded duplicate", "name: fixture\ndescription: LEGACY: fixture\nmetadata:\n  !!binary bmVzdGVk: one\n  nested: two", false},
		{"nested numeric duplicate", "name: fixture\ndescription: LEGACY: fixture\nmetadata: {0x1: one, 1: two}", false},
		{"distinct nested keys", "name: fixture\ndescription: LEGACY: fixture\nuser-invocable: false\ndisable-model-invocation: true\nmetadata: {null: one, '': two}", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			source := "---\n" + tt.block + "\n---\nBODY_472\n"
			path := writeSkillFile(t, filepath.Join(dir, "fixture"), "SKILL.md", source)
			d, diagnostics, err := Parse([]byte(source), path)
			if (err == nil) != tt.valid || d.Unavailable == tt.valid {
				t.Errorf("Parse valid=%v unavailable=%v err=%v", tt.valid, d.Unavailable, err)
			}
			if got := slices.ContainsFunc(diagnostics, func(d Diagnostic) bool { return d.Category == "invalid_frontmatter" }); got == tt.valid {
				t.Errorf("invalid_frontmatter = %v, valid = %v, diagnostics = %+v", got, tt.valid, diagnostics)
			}
			loaded, _, err := Load(d)
			if (err == nil) != tt.valid {
				t.Errorf("Load valid=%v err=%v", tt.valid, err)
			}
			if tt.valid && (d.Controls.UserInvocable || !d.Controls.DisableModelInvocation || loaded.Descriptor.Controls != d.Controls) {
				t.Errorf("controls changed: parsed=%+v loaded=%+v", d.Controls, loaded.Descriptor.Controls)
			}
			catalog := Discover(nil, DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{dir}})
			isFixture := func(d Descriptor) bool { return d.Meta.SkillFile == path }
			if slices.ContainsFunc(catalog.ModelEntries(), isFixture) || slices.ContainsFunc(catalog.UserEntries(), isFixture) {
				t.Error("restricted or invalid skill advertised")
			}
			unchanged, err := os.ReadFile(path)
			if err != nil || string(unchanged) != source {
				t.Fatalf("source rewritten: %q err=%v", unchanged, err)
			}
		})
	}
}

func TestSkillDescriptionRecoveryPreservesAliasMergeKey(t *testing.T) {
	t.Parallel()
	source := "---\nname: fixture\ndescription: LEGACY: fixture\nmetadata: &key <<\n*key: {user-invocable: false, disable-model-invocation: true}\n---\nBODY_472\n"
	d, _, err := Parse([]byte(source), filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || d.Unavailable {
		t.Fatalf("unavailable=%v err=%v", d.Unavailable, err)
	}
	if !d.Controls.UserInvocable || d.Controls.DisableModelInvocation {
		t.Fatalf("alias key interpreted as a merge: %+v", d.Controls)
	}
}

func TestSkillDescriptionDiscoveryLoadAndRepair(t *testing.T) {
	dir := t.TempDir()
	body := "# Fixture\n\nFIRST_472\n---\nLAST_923\n"
	source := "\ufeff" + strings.ReplaceAll("---\nname: recovered\ndescription: LEGACY: fixture\nuser-invocable: false\n---\n"+body, "\n", "\r\n")
	path := writeSkillFile(t, filepath.Join(dir, "recovered"), "SKILL.md", source)
	writeSkillFile(t, filepath.Join(dir, "healthy"), "SKILL.md", "---\nname: healthy\ndescription: healthy fixture\n---\nHEALTHY_23\n")
	broken := writeSkillFile(t, filepath.Join(dir, "broken"), "SKILL.md", "---\nname: broken\ndescription: [\n---\nBROKEN_34\n")
	opts := DiscoverOptions{HomeDir: t.TempDir(), ExtraDirs: []string{dir}}
	catalog := Discover(nil, opts)
	d, err := catalog.ResolveExact("recovered")
	if err != nil || d.Unavailable {
		t.Fatalf("recovered skill unavailable: %+v err=%v diagnostics=%+v", d, err, catalog.Diagnostics)
	}
	healthy, err := catalog.ResolveExact("healthy")
	if err != nil || healthy.Unavailable {
		t.Fatalf("healthy sibling unavailable: %+v err=%v", healthy, err)
	}
	if d, err := catalog.ResolveExact("broken"); err == nil && !d.Unavailable {
		t.Fatal("broken sibling available")
	}
	for _, d := range catalog.UserEntries() {
		if d.CatalogName == "recovered" {
			t.Fatal("user-invocable false advertised")
		}
	}
	loaded, _, err := Load(d)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(source))
	if loaded.Body != body || loaded.Digest != hex.EncodeToString(digest[:]) || loaded.Descriptor.Controls.UserInvocable {
		t.Fatalf("loaded source changed: %+v", loaded)
	}
	rendered := Render(loaded)
	document := decodeSkillDocument(t, rendered.Content)
	want := SkillDocument{Name: "recovered", Description: "LEGACY: fixture", Source: path, BaseDirectory: filepath.Dir(path), Instructions: body}
	if !reflect.DeepEqual(document, want) {
		t.Fatalf("rendered document=%+v want=%+v", document, want)
	}
	writeSkillFile(t, filepath.Dir(broken), filepath.Base(broken), "---\nname: broken\ndescription: repaired fixture\n---\nBROKEN_34\n")
	repaired, err := Discover(nil, opts).ResolveExact("broken")
	if err != nil || repaired.Unavailable {
		t.Fatalf("repaired source unavailable: %+v err=%v", repaired, err)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil || string(unchanged) != source {
		t.Fatalf("source rewritten: %q err=%v", unchanged, err)
	}
}

// Issue #4701: the strict parse path (valid YAML, so no description recovery)
// accepted a mapping whose resolved key appeared twice through an alias. The
// literal control won and the invalid string one vanished, so a skill that
// declared user-invocable twice was advertised. Parse must reject it.
func TestParseRejectsDuplicateResolvedAliasKey(t *testing.T) {
	t.Parallel()
	source := "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata: &key user-invocable\n*key: 'false'\nuser-invocable: true\n---\nBODY\n"
	descriptor, diagnostics, err := Parse([]byte(source), filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable {
		t.Fatalf("duplicate alias key accepted: unavailable=%v err=%v controls=%+v", descriptor.Unavailable, err, descriptor.Controls)
	}
	if !slices.ContainsFunc(diagnostics, func(d Diagnostic) bool { return d.Category == "invalid_frontmatter" }) {
		t.Errorf("diagnostics = %+v, want invalid_frontmatter", diagnostics)
	}
}

// Control for the alias-duplicate rows of
// TestSkillDescriptionRecoveryMappingBoundaries: the same recoverable shape
// succeeds when the alias key does not collide, so the duplicate is what
// recovery rejects rather than some other guard in the recovery path.
func TestParseRecoveryAcceptsDistinctAliasKey(t *testing.T) {
	t.Parallel()
	source := "---\nname: fixture\ndescription: LEGACY: fixture\nmetadata: &key user-invocable\n*key: false\n---\nBODY\n"
	descriptor, diagnostics, err := Parse([]byte(source), filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || descriptor.Unavailable {
		t.Fatalf("distinct alias key rejected: unavailable=%v err=%v diagnostics=%+v", descriptor.Unavailable, err, diagnostics)
	}
	if descriptor.Controls.UserInvocable {
		t.Errorf("user-invocable = %v, want false", descriptor.Controls.UserInvocable)
	}
	if !slices.ContainsFunc(diagnostics, func(d Diagnostic) bool { return d.Category == "unquoted_description" }) {
		t.Errorf("diagnostics = %+v, want unquoted_description", diagnostics)
	}
}

// Issue #4698: user-invocable declared after a document-end marker used to be
// silently ignored, so an absent control defaulted to true. Parse must reject
// the truncated document instead of advertising the skill.
func TestParseRejectsControlAfterDocumentEnd(t *testing.T) {
	t.Parallel()
	source := "---\nname: fixture\ndescription: 'LEGACY: fixture'\n...\nuser-invocable: false\n---\nBODY\n"
	descriptor, diagnostics, err := Parse([]byte(source), filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable {
		t.Fatalf("trailing control accepted: unavailable=%v err=%v controls=%+v", descriptor.Unavailable, err, descriptor.Controls)
	}
	if !slices.ContainsFunc(diagnostics, func(d Diagnostic) bool { return d.Category == "invalid_frontmatter" }) {
		t.Errorf("diagnostics = %+v, want invalid_frontmatter", diagnostics)
	}
}

func TestSkillControlsParseSkillFileRejectsQuotedBoolean(t *testing.T) {
	root := t.TempDir()
	path := writeSkillFile(t, filepath.Join(root, "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\nuser-invocable: \"false\"\n---\nBODY_941\n")

	if descriptor, ok := parseSkillFile(path); ok {
		t.Fatalf("parseSkillFile(%q) = %+v, true; want invalid control rejection", filepath.Base(path), descriptor)
	}
}

func TestSkillControlsRejectQuotedBoolean(t *testing.T) {
	raw := []byte("---\nname: probe\ndescription: fixture\nuser-invocable: \"false\"\n---\nBODY_941\n")
	d, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !d.Unavailable || d.CatalogName != "probe" {
		t.Fatalf("descriptor=%+v error=%v", d, err)
	}
	found := false
	for _, diagnostic := range diagnostics {
		found = found || diagnostic.Category == "invalid_control" && diagnostic.Field == "user-invocable"
	}
	if !found {
		t.Fatalf("diagnostics=%+v", diagnostics)
	}
}

func TestSkillControlsStrictBooleanValues(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		valid       bool
		wantDisable bool
		wantUser    bool
	}{
		{name: "omitted", valid: true, wantUser: true},
		{name: "true", value: "true", valid: true},
		{name: "false", value: "false", valid: true},
		{name: "quoted true", value: `"true"`},
		{name: "quoted false", value: `"false"`},
		{name: "yes", value: "yes"},
		{name: "number", value: "1"},
		{name: "null", value: "null"},
		{name: "sequence", value: "[true]"},
		{name: "map", value: "{enabled: true}"},
	}
	fields := []string{"disable-model-invocation", "user-invocable"}
	for _, field := range fields {
		for _, tt := range tests {
			t.Run(field+"/"+tt.name, func(t *testing.T) {
				raw := "---\nname: probe\ndescription: fixture\n"
				if tt.value != "" {
					raw += field + ": " + tt.value + "\n"
				}
				raw += "---\nBODY_941\n"

				descriptor, diagnostics, err := Parse([]byte(raw), filepath.Join(t.TempDir(), "SKILL.md"))
				if !tt.valid {
					if err == nil || !descriptor.Unavailable || descriptor.CatalogName != "probe" || descriptor.Meta.Name != "probe" {
						t.Fatalf("descriptor=%+v error=%v", descriptor, err)
					}
					assertDiagnostic(t, diagnostics, "invalid_control", field)
					return
				}
				if err != nil || descriptor.Unavailable {
					t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
				}
				wantDisable, wantUser := tt.wantDisable, tt.wantUser
				if tt.value != "" {
					value := tt.value == "true"
					if field == "disable-model-invocation" {
						wantDisable = value
						wantUser = true
					} else {
						wantDisable = false
						wantUser = value
					}
				}
				if descriptor.Controls.DisableModelInvocation != wantDisable || descriptor.Controls.UserInvocable != wantUser {
					t.Fatalf("controls=%+v, want disable=%v user=%v", descriptor.Controls, wantDisable, wantUser)
				}
			})
		}
	}
}

func TestSkillControlsPreserveValidControlWhenOtherIsInvalid(t *testing.T) {
	raw := []byte("---\nname: probe\ndescription: fixture\ndisable-model-invocation: true\nuser-invocable: null\n---\nBODY_941\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable || !descriptor.Controls.DisableModelInvocation {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "invalid_control", "user-invocable")
}

func TestSkillControlsValidateRequiredMetadata(t *testing.T) {
	tests := []struct {
		name        string
		metadata    string
		field       string
		catalogName string
	}{
		{name: "missing name", metadata: "description: fixture\n", field: "name"},
		{name: "blank name", metadata: "name: \"  \"\ndescription: fixture\n", field: "name"},
		{name: "non-string name", metadata: "name: 7\ndescription: fixture\n", field: "name"},
		{name: "missing description", metadata: "name: probe\n", field: "description", catalogName: "probe"},
		{name: "blank description", metadata: "name: probe\ndescription: \"  \"\n", field: "description", catalogName: "probe"},
		{name: "non-string description", metadata: "name: probe\ndescription: [fixture]\n", field: "description", catalogName: "probe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			descriptor, diagnostics, err := Parse([]byte("---\n"+tt.metadata+"---\nBODY_941\n"), filepath.Join(t.TempDir(), "SKILL.md"))
			if err == nil || !descriptor.Unavailable || descriptor.CatalogName != tt.catalogName {
				t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
			}
			assertDiagnostic(t, diagnostics, "invalid_metadata", tt.field)
			if tt.catalogName != "" && descriptor.Meta.Name != tt.catalogName {
				t.Fatalf("declared name not preserved: %+v", descriptor)
			}
		})
	}
}

func TestSkillControlsRejectInvalidNames(t *testing.T) {
	for _, name := range []string{"-probe", "probe name", "plugin:one:probe"} {
		t.Run(name, func(t *testing.T) {
			raw := []byte("---\nname: \"" + name + "\"\ndescription: fixture\n---\nBODY_941\n")
			descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
			if err == nil || !descriptor.Unavailable || descriptor.CatalogName != "" {
				t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
			}
			assertDiagnostic(t, diagnostics, "invalid_metadata", "name")
		})
	}
}

func TestSkillControlsRejectInvalidFrontmatter(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "missing frontmatter", raw: "BODY_941\n"},
		{name: "unclosed", raw: "---\nname: probe\ndescription: fixture\nBODY_941\n"},
		{name: "closed malformed yaml", raw: "---\nname: [probe\ndescription: fixture\n---\nBODY_941\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			descriptor, diagnostics, err := Parse([]byte(tt.raw), filepath.Join(t.TempDir(), "SKILL.md"))
			if err == nil || !descriptor.Unavailable {
				t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
			}
			assertDiagnostic(t, diagnostics, "invalid_frontmatter", "")
		})
	}
}

// A skill authored from scratch sometimes begins directly with its YAML fields
// and closes with "---", forgetting only the opening delimiter. Evener should
// read that block as frontmatter and say so with an advisory diagnostic.
func TestSkillControlsRecoverMissingOpeningDelimiter(t *testing.T) {
	raw := []byte("name: probe\ndescription: fixture\n---\nBODY_941\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || descriptor.Unavailable {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	if descriptor.CatalogName != "probe" || descriptor.Meta.Name != "probe" || descriptor.Meta.Description != "fixture" {
		t.Fatalf("descriptor=%+v", descriptor)
	}
	assertDiagnostic(t, diagnostics, "missing_frontmatter_delimiter", "")
}

// The recovery must not swallow ordinary body text that merely contains a
// "---" rule. Without both a name and a description in the leading block, the
// file is still malformed and still rejected.
func TestSkillControlsRejectDelimiterlessBodyWithoutName(t *testing.T) {
	raw := []byte("# Notes\nsteps: three\n---\nBODY_941\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "invalid_frontmatter", "")
}

// A block led by a Markdown heading is a body, not a delimiterless frontmatter
// block, even when it later holds name and description lines.
func TestSkillControlsRejectHeadingLedBlock(t *testing.T) {
	raw := []byte("# My Skill\n\nname: shadow\ndescription: shadow desc\n\n---\n\nreal body\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "invalid_frontmatter", "")
}

// A leading UTF-8 BOM must not change whether a file is read.
func TestSkillControlsRecoverThroughBOM(t *testing.T) {
	recoverable := []byte("\ufeffname: probe\ndescription: fixture\n---\nBODY_a1\n")
	descriptor, diagnostics, err := Parse(recoverable, filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || descriptor.Unavailable || descriptor.CatalogName != "probe" {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "missing_frontmatter_delimiter", "")

	wellFormed := []byte("\ufeff---\nname: probe\ndescription: fixture\n---\nBODY_a2\n")
	descriptor, diagnostics, err = Parse(wellFormed, filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || descriptor.Unavailable || descriptor.CatalogName != "probe" || len(diagnostics) != 0 {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}

	// One mark is framing and is dropped; a second is content, exactly as
	// frontmatter.Split reads it, so a two-mark skill is refused rather than
	// read differently from every other caller.
	twoMarks := []byte("\ufeff\ufeff---\nname: probe\ndescription: fixture\n---\nBODY_a3\n")
	descriptor, diagnostics, err = Parse(twoMarks, filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable {
		t.Fatalf("a two-mark skill was accepted: descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "invalid_frontmatter", "")
}

// A frontmatter value that ends in dashes must not be mistaken for the closing
// delimiter: the block closes on the next whole "---" line.
func TestSkillControlsRecoverKeepsValueEndingInDashes(t *testing.T) {
	raw := []byte("name: probe\ndescription: fine\nnote: see---\n---\nBODY_a3\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || descriptor.Unavailable || descriptor.CatalogName != "probe" {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	if descriptor.Meta.Metadata["note"] != "see---" {
		t.Fatalf("metadata=%+v", descriptor.Meta.Metadata)
	}
	assertDiagnostic(t, diagnostics, "missing_frontmatter_delimiter", "")
}

func TestSkillControlsAllowedToolsFormsAndDiagnostic(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{name: "string", value: "read_file", want: []string{"read_file"}},
		{name: "array", value: "[read_file, edit_file]", want: []string{"read_file", "edit_file"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte("---\nname: probe\ndescription: fixture\nallowed-tools: " + tt.value + "\n---\nBODY_941\n")
			descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
			if err != nil || descriptor.Unavailable || !reflect.DeepEqual(descriptor.Meta.AllowedTools, tt.want) {
				t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
			}
			assertDiagnostic(t, diagnostics, "allowed_tools_not_enforced", "allowed-tools")
		})
	}
}

func TestSkillControlsRejectMixedAllowedToolsArray(t *testing.T) {
	raw := []byte("---\nname: probe\ndescription: fixture\nallowed-tools: [read_file, 7]\n---\nBODY_941\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err == nil || !descriptor.Unavailable || descriptor.CatalogName != "probe" {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "invalid_metadata", "allowed-tools")
}

func TestSkillControlsDiagnoseUnsupportedContextWithoutActing(t *testing.T) {
	raw := []byte("---\nname: probe\ndescription: fixture\ncontext: fork\n---\nBODY_941\n")
	descriptor, diagnostics, err := Parse(raw, filepath.Join(t.TempDir(), "SKILL.md"))
	if err != nil || descriptor.Unavailable {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	assertDiagnostic(t, diagnostics, "unsupported_control", "context")
	if descriptor.Meta.Metadata["context"] != "fork" {
		t.Fatalf("metadata=%+v", descriptor.Meta.Metadata)
	}
}

func TestSkillControlsPreserveMetadataAndAbsoluteSource(t *testing.T) {
	relative := filepath.Join("relative", "probe", "SKILL.md")
	raw := []byte("---\nname: probe\ndescription: fixture\ntags: [one, two]\noptions:\n  nested: true\n---\nBODY_941\n")
	descriptor, diagnostics, err := Parse(raw, relative)
	if err != nil || descriptor.Unavailable || len(diagnostics) != 0 {
		t.Fatalf("descriptor=%+v diagnostics=%+v error=%v", descriptor, diagnostics, err)
	}
	if !filepath.IsAbs(descriptor.Meta.SkillFile) || descriptor.Meta.Dir != filepath.Dir(descriptor.Meta.SkillFile) {
		t.Fatalf("paths are not absolute and paired: %+v", descriptor.Meta)
	}
	if !reflect.DeepEqual(descriptor.Meta.Metadata["tags"], []any{"one", "two"}) {
		t.Fatalf("metadata=%+v", descriptor.Meta.Metadata)
	}
}

func assertDiagnostic(t *testing.T, diagnostics []Diagnostic, category, field string) {
	t.Helper()
	for _, diagnostic := range diagnostics {
		if diagnostic.Category == category && diagnostic.Field == field {
			if diagnostic.Source == "" || !filepath.IsAbs(diagnostic.Source) {
				t.Fatalf("diagnostic source is not absolute: %+v", diagnostic)
			}
			return
		}
	}
	t.Fatalf("missing diagnostic category=%q field=%q in %+v", category, field, diagnostics)
}

// A skill source is read whole at both discovery and load; a SKILL.md past the
// whole-file read cap must fail fast with that refusal instead of loading
// (issue #4556). The fixtures are sparse, so reaching the refusal costs no I/O.

// stretchOversize extends path to one byte past the whole-file read cap.
func stretchOversize(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s for stretch: %v", path, err)
	}
	defer f.Close()
	if err := f.Truncate(execenv.MaxWholeFileReadBytes + 1); err != nil {
		t.Fatalf("stretch %s oversize: %v", path, err)
	}
}

// TestSkillLoadRefusesAnOversizedSource pins Load: a SKILL.md past the cap
// fails the load with the read-limit refusal, not by parsing a huge body.
func TestSkillLoadRefusesAnOversizedSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	descriptor := parseLoadFixture(t, path, []byte("---\nname: probe\ndescription: fixture\n---\nbody\n"))
	stretchOversize(t, path)

	_, _, err := Load(descriptor)
	if _, capped := errors.AsType[*execenv.ReadLimitError](err); !capped {
		t.Fatalf("Load(oversized SKILL.md) err = %v, want the read-limit refusal", err)
	}
}

// TestParseSkillFileSkipsAnOversizedSource pins discovery: a SKILL.md past the
// cap reads as no skill at all, the way any unreadable source does.
func TestParseSkillFileSkipsAnOversizedSource(t *testing.T) {
	t.Parallel()
	path := writeSkillFile(t, t.TempDir(), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nbody\n")
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod SKILL.md: %v", err)
	}
	stretchOversize(t, path)
	if _, ok := parseSkillFile(path); ok {
		t.Fatal("parseSkillFile(oversized SKILL.md) = ok, want the skill skipped")
	}
}

// TestDiscoverSkipsAnOversizedSource pins the live discovery path (session
// start, plugin resolution) against an oversized SKILL.md: the source is
// skipped with an unreadable-source diagnostic instead of being ingested
// whole (issue #4556).
func TestDiscoverSkipsAnOversizedSource(t *testing.T) {
	t.Parallel()
	extra := t.TempDir()
	source := writeSkillFile(t, filepath.Join(extra, "probe"), "SKILL.md", "---\nname: probe\ndescription: fixture\n---\nbody\n")
	stretchOversize(t, source)

	catalog := Discover(execenv.NewLocalExecutionEnvironment(t.TempDir()), DiscoverOptions{ExtraDirs: []string{extra}})
	if _, ok := catalog.Entries["probe"]; ok {
		t.Fatalf("Discover admitted an oversized SKILL.md at %s", source)
	}
	for _, d := range catalog.Diagnostics {
		if d.Category == "unreadable_source" && d.Source == source {
			return
		}
	}
	t.Fatalf("Discover reported no unreadable-source diagnostic for %s: %+v", source, catalog.Diagnostics)
}

// writeSkillFile writes content as name under dir, creating dir when it does
// not exist, and returns the file path.
func writeSkillFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeSkillDocument(t *testing.T, content string) SkillDocument {
	t.Helper()
	const open, closeTag = "<skill-context>\n", "\n</skill-context>"
	encoded, ok := strings.CutPrefix(content, open)
	if !ok {
		t.Fatal("missing typed context envelope")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing typed context envelope terminator")
	}
	var doc SkillDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// fixtureRoot is t.TempDir() with symlinks resolved, for a fixture whose
// expectations are built from a directory discovery reports back.
//
// projectSkillDirs resolves the working directory before it scans it, so a
// skill found under the project root comes back with the resolved spelling.
//
// The directories discovery takes as given -- a home, a user skills
// directory, an extra directory, a plugin's own directory -- are reported
// back as they were passed, and fixtures for those keep using t.TempDir().
// The step itself is internal/testfs.CanonicalTempDir, whose doc carries the
// macOS symlink mechanics; this name only keeps the package's existing
// fixtures readable.
func fixtureRoot(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// TestMain runs the package's tests with TMPDIR and the user cache directory
// redirected into a private root that is removed when the run ends, so tests
// never touch the developer's real temp directory.
func TestMain(m *testing.M) {
	os.Exit(sandboxtest.Run(m, "evener-skill-test-"))
}
