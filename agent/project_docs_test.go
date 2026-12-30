package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/envvars/userdirs"
)

func TestLoadProjectDocs_WalksFromGitRootToWorkingDir_InDepthOrder(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Working directory is nested inside the repo.
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Instruction files at each level.
	_ = os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "a", "AGENTS.md"), []byte("A\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "a", "b", "AGENTS.md"), []byte("B\n"), 0o644)

	env := execenv.NewLocalExecutionEnvironment(nested)
	docs, truncated := LoadProjectDocs(env, "AGENTS.md")
	if truncated {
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
}

func TestLoadProjectDocs_TruncatesTo32KBAndAddsMarker(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	huge := strings.Repeat("x", projectDocByteBudget+4096)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(huge), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(root)
	docs, truncated := LoadProjectDocs(env, "AGENTS.md")
	if !truncated {
		t.Fatalf("expected truncation")
	}
	if got, want := len(docs), 1; got != want {
		t.Fatalf("docs: got %d want %d", got, want)
	}
	if !strings.Contains(docs[0].Content, projectDocTruncMark) {
		t.Fatalf("expected truncation marker, got:\n%s", docs[0].Content)
	}
}

// A doc that exactly fills the byte budget is kept whole.
func TestLoadProjectDocs_KeepsADocThatExactlyFillsTheBudget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	exact := strings.Repeat("x", projectDocByteBudget)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(exact), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	docs, truncated := LoadProjectDocs(execenv.NewLocalExecutionEnvironment(root), "AGENTS.md")
	if truncated || len(docs) != 1 || docs[0].Content != exact {
		t.Fatalf("exact-fit doc: truncated = %v, docs = %d, kept whole = %v", truncated, len(docs), len(docs) == 1 && docs[0].Content == exact)
	}
}

func markGitRoot(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("Mkdir .git: %v", err)
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644)
	run("add", "README.md")
	run("commit", "-m", "init")
}

func TestLoadUserDoc_ReadsTheConfigRootFile(t *testing.T) {
	t.Parallel()
	configRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(configRoot, "AGENTS.md"), []byte("PERSONAL\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	doc, ok := LoadUserDoc(filepath.Join(configRoot, "AGENTS.md"))
	if !ok {
		t.Fatal("expected the personal doc to load")
	}
	if doc.Path != filepath.Join(configRoot, "AGENTS.md") {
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
	blank := t.TempDir()
	if err := os.WriteFile(filepath.Join(blank, "AGENTS.md"), []byte("  \n\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, ok := LoadUserDoc(filepath.Join(blank, "AGENTS.md")); ok {
		t.Fatal("a blank file must not load")
	}
	if _, ok := LoadUserDoc(""); ok {
		t.Fatal("an empty path must not load")
	}
}

func TestLoadUserDoc_CollapsesTheHomeDirectoryToTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	configRoot := filepath.Join(home, ".config", "evener")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "AGENTS.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	doc, ok := LoadUserDoc(filepath.Join(configRoot, "AGENTS.md"))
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
	if err := os.WriteFile(filepath.Join(decoyRoot, UserDocFile), []byte("DECOY\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	wanted := filepath.Join(t.TempDir(), UserDocFile)
	if err := os.WriteFile(wanted, []byte("EXPLICIT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	doc, ok := LoadUserDoc(wanted)
	if !ok {
		t.Fatal("expected the explicitly named file to load")
	}
	if doc.Content != "EXPLICIT\n" {
		t.Fatalf("content = %q, want the file at the given path", doc.Content)
	}
}

func TestLoadInstructionDocs_PersonalDocComesFirst(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	configRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(configRoot, "AGENTS.md"), []byte("PERSONAL\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(root)
	docs, truncated := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if truncated {
		t.Fatal("did not expect truncation")
	}
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2 (%v)", len(docs), docs)
	}
	if docs[0].Path != filepath.Join(configRoot, "AGENTS.md") || docs[0].Content != "PERSONAL\n" {
		t.Fatalf("doc0 = %+v, want the personal doc first", docs[0])
	}
	if docs[1].Path != "AGENTS.md" || docs[1].Content != "ROOT\n" {
		t.Fatalf("doc1 = %+v, want the repo doc second", docs[1])
	}
}

func TestLoadInstructionDocs_MissingPersonalDocChangesNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	docs, _ := LoadInstructionDocs(env, filepath.Join(t.TempDir(), "AGENTS.md"), "AGENTS.md")
	if len(docs) != 1 || docs[0].Path != "AGENTS.md" {
		t.Fatalf("docs = %+v, want only the repo doc", docs)
	}
}

func TestLoadInstructionDocs_PersonalDocHasItsOwnBudget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	repo := strings.Repeat("r", projectDocByteBudget/2+1024)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(repo), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	configRoot := t.TempDir()
	personal := strings.Repeat("p", projectDocByteBudget/2)
	if err := os.WriteFile(filepath.Join(configRoot, "AGENTS.md"), []byte(personal), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(root)
	docs, truncated := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if truncated {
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
	root := t.TempDir()
	markGitRoot(t, root)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("ROOT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	configRoot := t.TempDir()
	huge := strings.Repeat("p", projectDocByteBudget+4096)
	if err := os.WriteFile(filepath.Join(configRoot, "AGENTS.md"), []byte(huge), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	docs, truncated := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if !truncated {
		t.Fatal("expected the personal doc to be truncated")
	}
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2; the repo doc survives an oversized personal doc", len(docs))
	}
	if !strings.Contains(docs[0].Content, userDocTruncMark) {
		t.Fatal("expected the personal truncation marker on the personal doc")
	}
	if len(docs[0].Content) > projectDocByteBudget+len(userDocTruncMark)+2 {
		t.Fatalf("the personal doc exceeds its own budget: %d bytes", len(docs[0].Content))
	}
	if docs[1].Content != "ROOT\n" {
		t.Fatalf("doc1 = %q, want the repo doc whole", docs[1].Content)
	}
}

func TestLoadInstructionDocs_OversizedRepoDocLeavesThePersonalDocIntact(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	huge := strings.Repeat("r", projectDocByteBudget+4096)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(huge), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	configRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(configRoot, "AGENTS.md"), []byte("PERSONAL\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	docs, truncated := LoadInstructionDocs(env, filepath.Join(configRoot, "AGENTS.md"), "AGENTS.md")
	if !truncated {
		t.Fatal("expected the repo doc to be truncated")
	}
	if len(docs) != 2 {
		t.Fatalf("docs: got %d want 2", len(docs))
	}
	if docs[0].Content != "PERSONAL\n" {
		t.Fatalf("doc0 = %q, want the personal doc whole", docs[0].Content)
	}
	if !strings.Contains(docs[1].Content, projectDocTruncMark) {
		t.Fatal("expected the project truncation marker on the repo doc")
	}
}

func TestPersonalDocPath_ConfiguredWins(t *testing.T) {
	t.Parallel()
	if got := personalDocPath("/hub/AGENTS.md"); got != "/hub/AGENTS.md" {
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
	if got := personalDocPath(""); got != "" {
		t.Fatalf("personalDocPath = %q, want no path when the config root is unresolvable", got)
	}
}

func TestPersonalDocPath_DefaultsUnderTheConfigRoot(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	want := filepath.Join(configHome, "evener", UserDocFile)
	if got := personalDocPath(""); got != want {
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
	if got, want := personalDocPath(""), filepath.Join(home, ".config", "evener", UserDocFile); got != want {
		t.Fatalf("personalDocPath = %q, want %q", got, want)
	}
	t.Setenv("HOME", "home")
	if got := personalDocPath(""); got != "" {
		t.Fatalf("personalDocPath = %q, want no path when every base is relative", got)
	}
}

// The same rule holds for a path an operator named outright: `--agents-doc
// ./AGENTS.md` resolves against the daemon's working directory exactly as a
// derived relative path does, so it is refused for the same reason.
func TestPersonalDocPath_RefusesARelativeConfiguredPath(t *testing.T) {
	t.Parallel()
	if got := personalDocPath("./AGENTS.md"); got != "" {
		t.Fatalf("personalDocPath = %q, want no path when the configured path is relative", got)
	}
}

// A hub hands over its own concrete config root, and stray whitespace around
// it must not switch the personal doc off: RestoreSessionFromMetaWithConfig
// trims the override it stores and LoadUserDoc trims the path it reads, so
// the resolver trims too.
func TestPersonalDocPath_TrimsSurroundingWhitespace(t *testing.T) {
	t.Parallel()
	if got := personalDocPath("  /hub/AGENTS.md  "); got != "/hub/AGENTS.md" {
		t.Fatalf("personalDocPath = %q, want the trimmed absolute path", got)
	}
}

// The default newSession fixture must read no ambient personal doc: with no
// explicit cfg it points AgentsDocPath at an isolated path that does not
// exist, so a <config root>/AGENTS.md in the test environment can never leak
// into the session's cached instruction docs.
func TestNewSession_DefaultIsolatesThePersonalDoc(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	if err := os.MkdirAll(filepath.Join(configHome, "evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "evener", UserDocFile), []byte("AMBIENT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sess := newSession(t)
	if got := personalDocPath(sess.cfg.AgentsDocPath); got == "" {
		t.Fatal("default AgentsDocPath resolves to no path, want an isolated path")
	}
	if _, ok := LoadUserDoc(personalDocPath(sess.cfg.AgentsDocPath)); ok {
		t.Fatalf("default AgentsDocPath %q loads a personal doc, want an absent one", sess.cfg.AgentsDocPath)
	}
	for _, doc := range sess.projectDocs {
		if doc.Content == "AMBIENT\n" {
			t.Fatalf("cached project docs contain the ambient personal doc: %+v", sess.projectDocs)
		}
	}
}

// The budget is counted in bytes, so it can land inside a multi-byte rune: a
// doc of two-byte runes cut at an odd byte would put half a rune into the
// system prompt. The cut keeps whole runes and never invalid UTF-8.
func TestTruncateDocKeepsRuneBoundaries(t *testing.T) {
	t.Parallel()
	content := strings.Repeat("é", 8)
	for _, remain := range []int{7, 6} {
		got, kept := truncateDoc(content, remain, userDocTruncMark)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateDoc(remain=%d) = %q, want valid UTF-8", remain, got)
		}
		if kept != 6 {
			t.Fatalf("truncateDoc(remain=%d) kept = %d, want 6", remain, kept)
		}
		want := content[:6] + "\n" + userDocTruncMark + "\n"
		if got != want {
			t.Fatalf("truncateDoc(remain=%d) = %q, want %q (three whole runes plus the marker)", remain, got, want)
		}
	}
	// When remaining budget is smaller than the first multi-byte rune, kept must be 0.
	if _, kept := truncateDoc("é", 1, projectDocTruncMark); kept != 0 {
		t.Fatalf("truncateDoc(remain=1 on 2-byte rune) kept = %d, want 0", kept)
	}
}

func TestLoadProjectDocs_RecordsTruncatedAndOmittedEntries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	mid := filepath.Join(root, "mid")
	deep := filepath.Join(mid, "deep")
	writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 20_000))
	writeTestFile(t, filepath.Join(mid, "AGENTS.md"), strings.Repeat("b", 18_000))
	writeTestFile(t, filepath.Join(deep, "AGENTS.md"), strings.Repeat("c", 4_000))
	// Empty trailing files lose no instructions and must not be reported as omitted.
	writeTestFile(t, filepath.Join(deep, "EXTRA.md"), "")

	docs, entries := loadProjectDocs(execenv.NewLocalExecutionEnvironment(deep), "AGENTS.md", "EXTRA.md")
	if got, want := len(docs), 2; got != want {
		t.Fatalf("loaded docs = %d, want %d (omitted trailing file must not be added to prompt)", got, want)
	}
	wantEntries := []instructionDocEntry{
		{path: "AGENTS.md", size: 20_000, kept: 20_000},
		{path: filepath.Join("mid", "AGENTS.md"), size: 18_000, kept: projectDocByteBudget - 20_000},
		{path: filepath.Join("mid", "deep", "AGENTS.md"), size: 4_000, kept: 0},
	}
	if len(entries) != len(wantEntries) {
		t.Fatalf("entries = %+v, want %+v", entries, wantEntries)
	}
	for i, want := range wantEntries {
		if entries[i] != want {
			t.Fatalf("entries[%d] = %+v, want %+v", i, entries[i], want)
		}
	}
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
