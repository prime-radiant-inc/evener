package bundled

import (
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func FuzzAssets(f *testing.F) {
	for _, seed := range []uint8{0, 1, 2} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, which uint8) {
		var filesystem fs.FS
		switch which % 3 {
		case 0:
			filesystem = Agents()
		case 1:
			filesystem = Skills()
		default:
			filesystem = Plugins()
		}
		entries, err := fs.ReadDir(filesystem, ".")
		if err != nil || len(entries) == 0 {
			t.Fatalf("embedded assets unavailable: entries=%d err=%v", len(entries), err)
		}
	})
}

func TestEmbeddedAssetRootsAreNonEmpty(t *testing.T) {
	for name, root := range map[string]func() fs.FS{
		"agents":  Agents,
		"skills":  Skills,
		"plugins": Plugins,
	} {
		t.Run(name, func(t *testing.T) {
			entries, err := fs.ReadDir(root(), ".")
			if err != nil || len(entries) == 0 {
				t.Fatalf("embedded assets unavailable: entries=%d err=%v", len(entries), err)
			}
		})
	}
}

func TestMustSubPanics(t *testing.T) {
	old := subFS
	subFS = func(fs.FS, string) (fs.FS, error) { return nil, errors.New("broken") }
	t.Cleanup(func() { subFS = old })
	defer func() {
		if recover() == nil {
			t.Fatal("mustSub did not panic")
		}
	}()
	_ = mustSub("missing")
}

func bundledMeta(t *testing.T, filesystem fs.FS, name string) map[string]any {
	t.Helper()
	raw, err := fs.ReadFile(filesystem, name)
	if err != nil {
		t.Fatalf("read bundled asset %s: %v", name, err)
	}
	block, ok := strings.CutPrefix(string(raw), "---\n")
	if !ok {
		t.Fatalf("bundled asset %s has no frontmatter", name)
	}
	block, _, ok = strings.Cut(block, "\n---\n")
	if !ok {
		t.Fatalf("bundled asset %s frontmatter is not closed", name)
	}
	meta := map[string]any{}
	if err := yaml.Unmarshal([]byte(block), &meta); err != nil {
		t.Fatalf("parse bundled asset %s frontmatter: %v", name, err)
	}
	if len(meta) == 0 {
		t.Fatalf("bundled asset %s carries no frontmatter metadata", name)
	}
	return meta
}

// bundledMetaString returns a required string frontmatter field.
func bundledMetaString(t *testing.T, meta map[string]any, key string) string {
	t.Helper()
	s, ok := meta[key].(string)
	if !ok || s == "" {
		t.Fatalf("frontmatter field %q = %#v, want a non-empty string", key, meta[key])
	}
	return s
}

// Not parallel: Skills reads the package-wide subFS seam.
func TestMemoryGardeningBundled(t *testing.T) {
	meta := bundledMeta(t, Skills(), "gardening-memory/SKILL.md")
	if name := bundledMetaString(t, meta, "name"); name != "gardening-memory" {
		t.Fatalf("skill name=%q", name)
	}
	_ = bundledMetaString(t, meta, "description")
}

// Not parallel: Skills reads the package-wide subFS seam.
func TestCodeModeSkillsBundled(t *testing.T) {
	for _, name := range []string{"using-code-mode", "writing-code-workflows", "building-js-workbenches"} {
		meta := bundledMeta(t, Skills(), name+"/SKILL.md")
		if got := bundledMetaString(t, meta, "name"); got != name {
			t.Fatalf("skill name=%q, want %q", got, name)
		}
		_ = bundledMetaString(t, meta, "description")
	}
}

// Not parallel: Skills reads the package-wide subFS seam.
func TestCodeModeSkillReferencesBundled(t *testing.T) {
	for _, name := range []string{"api-reference.md", "examples.md", "tutorial.md", "workflows.md"} {
		path := "using-code-mode/references/" + name
		raw, err := fs.ReadFile(Skills(), path)
		if err != nil {
			t.Fatalf("read bundled reference %s: %v", path, err)
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			t.Fatalf("bundled reference %s is empty", path)
		}
	}
}

var skillReferencePath = regexp.MustCompile("`(references/[a-z-]+\\.md)`")

// An agent loads the documents this skill names, so a name with no document
// sends it to an error, and a document with no name is never found.
//
// Not parallel: Skills reads the package-wide subFS seam.
func TestOperatingEvenerNamesExactlyItsReferences(t *testing.T) {
	const name = "operating-evener"
	meta := bundledMeta(t, Skills(), name+"/SKILL.md")
	if got := bundledMetaString(t, meta, "name"); got != name {
		t.Fatalf("skill name=%q, want %q", got, name)
	}
	raw, err := fs.ReadFile(Skills(), name+"/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, match := range skillReferencePath.FindAllStringSubmatch(string(raw), -1) {
		named = append(named, name+"/"+match[1])
	}
	slices.Sort(named)
	shipped, err := fs.Glob(Skills(), name+"/references/*.md")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(named, shipped) {
		t.Fatalf("SKILL.md names %v, but the skill ships %v", named, shipped)
	}
}

// bundledMetaStringList returns a required list-of-strings frontmatter field,
// as YAML decodes a flow or block sequence.
func bundledMetaStringList(t *testing.T, meta map[string]any, key string) []string {
	t.Helper()
	items, ok := meta[key].([]any)
	if !ok {
		t.Fatalf("frontmatter field %q = %#v, want a list", key, meta[key])
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("frontmatter field %q entry %#v, want a string", key, item)
		}
		out = append(out, s)
	}
	return out
}

// TestBundledCoordinatorUsesDelegateAndShellIdentities pins the
// coordinator agent's declared capability surface, not the wording of its role
// prompt. The runtime consumes the frontmatter tools: list as an allowlist
// (baseSubagentToolPolicy hands it to Registry.Restrict), so
// the stable delegate/shell control tools must be named there. Prose cannot
// prove a capability; a tools: entry can, and the agent package's
// TestBundledAgentToolListsNameRegisteredTools additionally proves every entry
// resolves to a registered tool.
//
// Not parallel: Plugins() reads the package-wide subFS seam that
// TestMustSubPanics swaps out.
func TestBundledCoordinatorUsesDelegateAndShellIdentities(t *testing.T) {
	meta := bundledMeta(t, Plugins(), "coordinator-workflow/agents/coordinator.md")
	if name := bundledMetaString(t, meta, "name"); name != "coordinator" {
		t.Fatalf("coordinator agent name = %q, want %q", name, "coordinator")
	}
	tools := bundledMetaStringList(t, meta, "tools")
	for _, want := range []string{
		"delegate_send",   // steer a running delegate by its stable dlg_ identity
		"job_status",      // read a delegate's status, or a shell job's
		"job_list",        // enumerate delegates and shell jobs
		"job_stop",        // stop a delegate tree or a shell job
		"read_transcript", // read a delegate's transcript (job:<id> reads are shell-only)
	} {
		if !slices.Contains(tools, want) {
			t.Errorf("coordinator tools = %v, missing stable delegate/shell control tool %q", tools, want)
		}
	}
}

// TestBundledSubagentCanDelegateAndFollowUp pins the subagent's declared
// capability surface, not the wording of its role prompt. The subagent
// delegates in turn, and delegate_send reaches only its own delegates, so
// delegate and delegate_send must both be in the tools: allowlist. It reaches
// its parent through communicate, the session result tool injected for every
// session regardless of tools:, so communicate is not an allowlist entry the
// shipped asset can or should declare; the agent package's communicate tests
// cover it.
//
// Not parallel: Agents() reads the package-wide subFS seam that TestMustSubPanics
// swaps out.
func TestBundledSubagentCanDelegateAndFollowUp(t *testing.T) {
	meta := bundledMeta(t, Agents(), "subagent.md")
	if name := bundledMetaString(t, meta, "name"); name != "subagent" {
		t.Fatalf("subagent agent name = %q, want %q", name, "subagent")
	}
	tools := bundledMetaStringList(t, meta, "tools")
	for _, want := range []string{"delegate", "delegate_send"} {
		if !slices.Contains(tools, want) {
			t.Errorf("subagent tools = %v, missing %q", tools, want)
		}
	}
}
