package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/envvars/userdirs"
)

func requireTruncatedDoc(t *testing.T, content, prefix string) {
	t.Helper()
	marker, ok := strings.CutPrefix(content, strings.TrimSuffix(prefix, "\n")+"\n")
	if !ok || strings.TrimSpace(marker) == "" || strings.Count(marker, "\n") != 1 || !strings.HasSuffix(marker, "\n") {
		t.Fatalf("expected %d original bytes followed by a marker line; got %d bytes", len(prefix), len(content))
	}
}

func TestLoadProjectDocs_TruncatesTo32KBAndAddsMarker(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)

	huge := strings.Repeat("x", projectDocByteBudget+4096)
	touchFile(t, filepath.Join(root, "AGENTS.md"), huge)

	env := execenv.NewLocalExecutionEnvironment(root)
	docs, overflow := LoadProjectDocs(env, "AGENTS.md")
	if overflow == nil {
		t.Fatalf("expected truncation")
	}
	if got, want := len(docs), 1; got != want {
		t.Fatalf("docs: got %d want %d", got, want)
	}
	requireTruncatedDoc(t, docs[0].Content, huge[:32_768])
}

// A doc that exactly fills the byte budget is kept whole.
func TestLoadProjectDocs_KeepsADocThatExactlyFillsTheBudget(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	exact := strings.Repeat("x", projectDocByteBudget)
	touchFile(t, filepath.Join(root, "AGENTS.md"), exact)

	docs, overflow := LoadProjectDocs(execenv.NewLocalExecutionEnvironment(root), "AGENTS.md")
	if overflow != nil || len(docs) != 1 || docs[0].Content != exact {
		t.Fatalf("exact-fit doc: truncated = %v, docs = %d, kept whole = %v", overflow != nil, len(docs), len(docs) == 1 && docs[0].Content == exact)
	}
}

func TestLoadInstructionDocs_PersonalDocHasItsOwnBudget(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	repo := strings.Repeat("r", projectDocByteBudget/2+1024)
	touchFile(t, filepath.Join(root, "AGENTS.md"), repo)
	configRoot := t.TempDir()
	personal := strings.Repeat("p", projectDocByteBudget/2)
	touchFile(t, filepath.Join(configRoot, "AGENTS.md"), personal)

	env := execenv.NewLocalExecutionEnvironment(root)
	docs, overflow := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if overflow != nil {
		t.Fatal("neither doc exceeds its own budget; expected no truncation")
	}
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2", len(docs))
	}
	if docs[0].Content != personal {
		t.Fatal("the personal doc must land intact")
	}
	if docs[1].Content != repo {
		t.Fatal("the repo doc must land intact; the personal doc does not spend the repo's budget")
	}
}

func TestLoadInstructionDocs_OversizedPersonalDocIsTruncatedAlone(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	touchFile(t, filepath.Join(root, "AGENTS.md"), "ROOT\n")
	configRoot := t.TempDir()
	huge := strings.Repeat("p", projectDocByteBudget+4096)
	touchFile(t, filepath.Join(configRoot, "AGENTS.md"), huge)
	env := execenv.NewLocalExecutionEnvironment(root)
	docs, overflow := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2; the repo doc survives an oversized personal doc", len(docs))
	}
	want := instructionDocEntry{path: docs[0].Path, size: len(huge), kept: 32_768}
	if overflow == nil || overflow.personal != want || len(overflow.project) != 0 {
		t.Fatalf("personal-only overflow = %+v, want only %+v", overflow, want)
	}
	requireTruncatedDoc(t, docs[0].Content, huge[:32_768])
	if docs[1].Content != "ROOT\n" {
		t.Fatalf("doc1 = %q, want the repo doc whole", docs[1].Content)
	}

	t.Run("first nonblank rune beyond the budget", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "personal.md")
		blank := " " + strings.Repeat("\u3000", 12_000)
		touchFile(t, path, blank)
		if docs, overflow := LoadInstructionDocs(nil, path); len(docs) != 0 || overflow != nil {
			t.Fatal("an oversized blank personal file must stay absent")
		}
		touchFile(t, path, blank+"x")
		docs, overflow := LoadInstructionDocs(nil, path)
		if len(docs) != 1 || overflow == nil || overflow.personal.size != len(blank)+1 || overflow.personal.kept != 32_767 {
			t.Fatalf("docs = %d, overflow = %+v", len(docs), overflow)
		}
		requireTruncatedDoc(t, docs[0].Content, blank[:32_767])
	})
}

func TestLoadInstructionDocs_OversizedRepoDocLeavesThePersonalDocIntact(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	huge := strings.Repeat("r", projectDocByteBudget+4096)
	touchFile(t, filepath.Join(root, "AGENTS.md"), huge)
	configRoot := t.TempDir()
	touchFile(t, filepath.Join(configRoot, "AGENTS.md"), "PERSONAL\n")
	env := execenv.NewLocalExecutionEnvironment(root)
	docs, overflow := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if overflow == nil {
		t.Fatal("expected the repo doc to be truncated")
	}
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2", len(docs))
	}
	if docs[0].Content != "PERSONAL\n" {
		t.Fatalf("doc0 = %q, want the personal doc whole", docs[0].Content)
	}
	requireTruncatedDoc(t, docs[1].Content, huge[:32_768])
}

func TestPersonalDocPath_ConfiguredWins(t *testing.T) {
	t.Parallel()
	if got := PersonalDocPath("/hub/AGENTS.md", "AGENTS.md"); got != "/hub/AGENTS.md" {
		t.Fatalf("personalDocPath = %q, want the configured path untouched", got)
	}
}

// A daemon whose config root cannot be resolved must read no personal doc at
// all: joining an empty root would leave the relative "AGENTS.md", and the
// daemon would take whatever file sits in its working directory as the user's
// own instructions.
func TestPersonalDocPath_EmptyRootIsEmpty(t *testing.T) {
	t.Setenv("HOME", "home") // relative: names no home
	t.Setenv("XDG_CONFIG_HOME", "")
	if got := PersonalDocPath("", "AGENTS.md"); got != "" {
		t.Fatalf("personalDocPath = %q, want no path when the config root is unresolvable", got)
	}
}

func TestPersonalDocPath_DefaultsUnderTheConfigRoot(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	want := filepath.Join(configHome, "evener", "AGENTS.md")
	if got := PersonalDocPath("", "AGENTS.md"); got != want {
		t.Fatalf("personalDocPath = %q, want %q", got, want)
	}
}

// A relative XDG_CONFIG_HOME is ignored, so the repository's
// conf/evener/AGENTS.md never becomes the user's standing instructions: the
// path falls back to the home, and with a relative home too there is none.
func TestPersonalDocPath_IgnoresARelativeRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "conf")
	if got, want := PersonalDocPath("", "AGENTS.md"), filepath.Join(home, ".config", "evener", "AGENTS.md"); got != want {
		t.Fatalf("personalDocPath = %q, want %q", got, want)
	}
	t.Setenv("HOME", "home")
	if got := PersonalDocPath("", "AGENTS.md"); got != "" {
		t.Fatalf("personalDocPath = %q, want no path when every base is relative", got)
	}
}

// The same rule holds for a path an operator named outright: `--agents-doc
// ./AGENTS.md` resolves against the daemon's working directory exactly as a
// derived relative path does, so it is refused for the same reason.
func TestPersonalDocPath_RefusesARelativeConfiguredPath(t *testing.T) {
	t.Parallel()
	if got := PersonalDocPath("./AGENTS.md", "AGENTS.md"); got != "" {
		t.Fatalf("personalDocPath = %q, want no path when the configured path is relative", got)
	}
}

// A hub hands over its own concrete config root, and stray whitespace around
// it must not switch the personal doc off: RestoreSessionFromMetaWithConfig
// trims the override it stores and LoadUserDoc trims the path it reads, so
// the resolver trims too.
func TestPersonalDocPath_TrimsSurroundingWhitespace(t *testing.T) {
	t.Parallel()
	if got := PersonalDocPath("  /hub/AGENTS.md  ", "AGENTS.md"); got != "/hub/AGENTS.md" {
		t.Fatalf("personalDocPath = %q, want the trimmed absolute path", got)
	}
}

// The budget is counted in bytes, so it can land inside a multi-byte rune: a
// doc of two-byte runes cut at an odd byte would put half a rune into the
// system prompt. The cut keeps whole runes and never invalid UTF-8.
func TestTruncateDocKeepsRuneBoundaries(t *testing.T) {
	t.Parallel()
	content := strings.Repeat("é", 8)
	for _, remain := range []int{7, 6} {
		got, kept := truncateDoc(content, remain, "!")
		if !utf8.ValidString(got) {
			t.Fatalf("truncateDoc(remain=%d) = %q, want valid UTF-8", remain, got)
		}
		if kept != 6 {
			t.Fatalf("truncateDoc(remain=%d) kept = %d, want 6", remain, kept)
		}
		want := content[:6] + "\n!\n"
		if got != want {
			t.Fatalf("truncateDoc(remain=%d) = %q, want %q (three whole runes plus the marker)", remain, got, want)
		}
	}
	// When remaining budget is smaller than the first multi-byte rune, kept must be 0.
	if _, kept := truncateDoc("é", 1, "!"); kept != 0 {
		t.Fatalf("truncateDoc(remain=1 on 2-byte rune) kept = %d, want 0", kept)
	}
}

func TestLoadProjectDocs_RecordsTruncatedAndOmittedEntries(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	mid := filepath.Join(root, "mid")
	deep := filepath.Join(mid, "deep")
	touchFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 20_000))
	touchFile(t, filepath.Join(mid, "AGENTS.md"), strings.Repeat("b", 18_000))
	touchFile(t, filepath.Join(deep, "AGENTS.md"), strings.Repeat("c", 4_000))
	// Empty trailing files lose no instructions and must not be reported as omitted.
	touchFile(t, filepath.Join(deep, "EXTRA.md"), "")

	env := execenv.NewLocalExecutionEnvironment(deep)
	docs, overflow := LoadProjectDocs(env, "AGENTS.md", "EXTRA.md")
	if got, want := len(docs), 2; got != want {
		t.Fatalf("loaded docs = %d, want %d (omitted trailing file must not be added to prompt)", got, want)
	}
	wantEntries := []instructionDocEntry{
		{path: "AGENTS.md", size: 20_000, kept: 20_000},
		{path: filepath.Join("mid", "AGENTS.md"), size: 18_000, kept: projectDocByteBudget - 20_000},
		{path: filepath.Join("mid", "deep", "AGENTS.md"), size: 4_000, kept: 0},
	}
	if overflow == nil || overflow.personal != (instructionDocEntry{}) || !slices.Equal(overflow.project, wantEntries) {
		t.Fatalf("project-only overflow = %+v, want only %+v", overflow, wantEntries)
	}
	requireTruncatedDoc(t, docs[1].Content, strings.Repeat("b", 12_768))

	personal := filepath.Join(t.TempDir(), "personal.md")
	prefix := strings.Repeat("p", 32_767) + "\n"
	body := prefix + "tail"
	touchFile(t, personal, body)
	raw, ok := LoadUserDoc(personal)
	if !ok {
		t.Fatal("missing personal fixture")
	}
	wantPersonal := instructionDocEntry{path: raw.Path, size: len(body), kept: len(prefix)}
	both, combined := LoadInstructionDocs(env, personal, "AGENTS.md", "EXTRA.md")
	if combined == nil || combined.personal != wantPersonal || !slices.Equal(combined.project, wantEntries) {
		t.Fatalf("combined overflow = %+v, want personal %+v and project %+v", combined, wantPersonal, wantEntries)
	}
	if len(both) != 3 || both[0].Path != raw.Path || !slices.Equal(both[1:], docs) {
		t.Fatalf("personal input changed the project documents or omissions: %d docs", len(both))
	}
	requireTruncatedDoc(t, both[0].Content, prefix)
}

func TestFormatByteCount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   int
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{999, "999 B"},
		{1_000, "1,000 B"},
		{32_768, "32,768 B"},
		{1_048_576, "1,048,576 B"},
	}
	for _, tc := range cases {
		if got := formatByteCount(tc.in); got != tc.want {
			t.Fatalf("formatByteCount(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoadProjectDocs_WalksFromGitRootToWorkingDir_InDepthOrder(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)

	nested := filepath.Join(root, "a", "b")
	touchFile(t, filepath.Join(root, "AGENTS.md"), "ROOT\n")
	touchFile(t, filepath.Join(root, "a", "AGENTS.md"), "A\n")
	touchFile(t, filepath.Join(nested, "AGENTS.md"), "B\n")

	env := execenv.NewLocalExecutionEnvironment(nested)
	docs, overflow := LoadProjectDocs(env, "AGENTS.md")
	if overflow != nil {
		t.Fatalf("did not expect truncation")
	}
	if got, want := len(docs), 3; got != want {
		t.Fatalf("docs: got %d want %d (%v)", got, want, docs)
	}
	if docs[0].Path != "AGENTS.md" {
		t.Fatalf("doc0 path: %q", docs[0].Path)
	}
	if docs[1].Path != filepath.Join("a", "AGENTS.md") {
		t.Fatalf("doc1 path: %q", docs[1].Path)
	}
	if docs[2].Path != filepath.Join("a", "b", "AGENTS.md") {
		t.Fatalf("doc2 path: %q", docs[2].Path)
	}
	if docs, overflow := LoadProjectDocs(nil, "AGENTS.md"); docs != nil || overflow != nil {
		t.Fatal("absent workspace must return nil docs without overflow")
	}
	if docs, overflow := LoadProjectDocs(env, "missing"); docs == nil || len(docs) != 0 || overflow != nil {
		t.Fatal("valid empty search must return an empty slice without overflow")
	}
}

func TestLoadUserDoc_ReadsTheConfigRootFile(t *testing.T) {
	t.Parallel()
	configRoot := t.TempDir()
	path := filepath.Join(configRoot, "AGENTS.md")
	touchFile(t, path, "PERSONAL\n")
	doc, ok := LoadUserDoc(path)
	if !ok {
		t.Fatal("expected the personal doc to load")
	}
	if doc.Path != path {
		t.Fatalf("path: %q", doc.Path)
	}
	if doc.Content != "PERSONAL\n" {
		t.Fatalf("content: %q", doc.Content)
	}
}

func TestLoadUserDoc_MissingOrBlankFileIsAbsent(t *testing.T) {
	t.Parallel()
	if _, ok := LoadUserDoc(filepath.Join(t.TempDir(), "AGENTS.md")); ok {
		t.Fatal("a missing file must not load")
	}
	blank := filepath.Join(t.TempDir(), "AGENTS.md")
	touchFile(t, blank, "  \n\n")
	if _, ok := LoadUserDoc(blank); ok {
		t.Fatal("a blank file must not load")
	}
	if _, ok := LoadUserDoc(""); ok {
		t.Fatal("an empty path must not load")
	}
}

func TestLoadUserDoc_CollapsesTheHomeDirectoryToTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".config", "evener", "AGENTS.md")
	touchFile(t, path, "x\n")
	doc, ok := LoadUserDoc(path)
	if !ok {
		t.Fatal("expected the personal doc to load")
	}
	if doc.Path != "~/.config/evener/AGENTS.md" {
		t.Fatalf("path: %q, want the tilde-collapsed display path", doc.Path)
	}
}

// The path the loader is handed is the file it reads, whatever the process
// environment would resolve on its own: a hub whose launch config overrides
// XDG_CONFIG_HOME per launch hands its own concrete path to the session, and
// Settings and that session have to agree on the file.
func TestLoadUserDoc_ReadsTheGivenPathNotTheEnvironment(t *testing.T) {
	decoyConfigHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", decoyConfigHome)
	decoyRoot := userdirs.DefaultConfigRoot()
	if err := os.MkdirAll(decoyRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	touchFile(t, filepath.Join(decoyRoot, "AGENTS.md"), "DECOY\n")
	wanted := filepath.Join(t.TempDir(), "AGENTS.md")
	touchFile(t, wanted, "EXPLICIT\n")

	doc, ok := LoadUserDoc(wanted)
	if !ok {
		t.Fatal("expected the explicitly named file to load")
	}
	if doc.Content != "EXPLICIT\n" {
		t.Fatalf("content = %q, want the file at the given path", doc.Content)
	}
	if docs, overflow := LoadInstructionDocs(nil, ""); docs == nil || len(docs) != 0 || overflow != nil {
		t.Fatal("empty user path must disable the personal doc even with a populated config root")
	}
}

func requireUserDoc(t *testing.T, path string) InstructionDoc {
	t.Helper()
	doc, ok := LoadUserDoc(path)
	if !ok || doc.Path == "" {
		t.Fatalf("missing personal document for %q", path)
	}
	return doc
}

func TestLoadInstructionDocs_PersonalDocComesFirst(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	touchFile(t, filepath.Join(root, "AGENTS.md"), "ROOT\n")
	personalPath := filepath.Join(t.TempDir(), "AGENTS.md")
	touchFile(t, personalPath, "PERSONAL\n")

	env := execenv.NewLocalExecutionEnvironment(root)
	docs, overflow := LoadInstructionDocs(env, personalPath, "AGENTS.md")
	if overflow != nil {
		t.Fatal("did not expect truncation")
	}
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2 (%v)", len(docs), docs)
	}
	if docs[0].Path != personalPath || docs[0].Content != "PERSONAL\n" {
		t.Fatalf("doc0 = %+v, want the personal doc first", docs[0])
	}
	if docs[1].Path != "AGENTS.md" || docs[1].Content != "ROOT\n" {
		t.Fatalf("doc1 = %+v, want the repo doc second", docs[1])
	}

	t.Run("same file in both scopes and repeated provider names", func(t *testing.T) {
		path := filepath.Join(root, "AGENTS.md")
		touchFile(t, filepath.Join(root, "extra"), "other")
		want := []InstructionDoc{{Path: requireUserDoc(t, path).Path, Content: "ROOT\n"}, docs[1], {Path: "extra", Content: "other"}, docs[1]}
		got, overflow := LoadInstructionDocs(env, path, "AGENTS.md", " ", " extra ", "AGENTS.md")
		if overflow != nil || !slices.Equal(got, want) {
			t.Fatalf("repeated inputs: docs = %+v, overflow = %+v", got, overflow)
		}
		body := strings.Repeat("x", 32_769)
		touchFile(t, path, body)
		if raw := requireUserDoc(t, path); raw.Content != body {
			t.Fatal("the standalone loader must read the entire file")
		}
		personal, personalCut := LoadInstructionDocs(nil, path)
		project, projectCut := LoadProjectDocs(env, "AGENTS.md")
		both, bothCut := LoadInstructionDocs(env, path, "AGENTS.md")
		if personalCut == nil || projectCut == nil || bothCut == nil || len(both) != 2 || !slices.Equal(personal, both[:1]) || !slices.Equal(project, both[1:]) {
			t.Fatal("combined overflow must preserve each independently truncated document")
		}
		if both[0].Content == both[1].Content {
			t.Fatal("identical input must have distinct markers in the two scopes")
		}
	})
}

func TestLoadInstructionDocs_MissingPersonalDocChangesNothing(t *testing.T) {
	t.Parallel()
	root := gitProbeRoot(t)
	touchFile(t, filepath.Join(root, "AGENTS.md"), "ROOT\n")
	env := execenv.NewLocalExecutionEnvironment(root)
	docs, _ := LoadInstructionDocs(env, filepath.Join(t.TempDir(), "AGENTS.md"), "AGENTS.md")
	if len(docs) != 1 || docs[0].Path != "AGENTS.md" {
		t.Fatalf("docs = %+v, want only the repo doc", docs)
	}
}
