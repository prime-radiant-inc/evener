package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/envvars/userdirs"
)

func TestLoadProjectDocs_WalksFromGitRootToWorkingDir_InDepthOrder(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Working directory is nested inside the repo.
	nested := filepath.Join(root, "a", "b")
	writeTestFile(t, filepath.Join(root, "AGENTS.md"), "ROOT\n")
	writeTestFile(t, filepath.Join(root, "a", "AGENTS.md"), "A\n")
	writeTestFile(t, filepath.Join(nested, "AGENTS.md"), "B\n")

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
	if docs, truncated := LoadProjectDocs(nil, UserDocFile); docs != nil || truncated {
		t.Fatal("absent workspace must return nil docs without overflow")
	}
	if docs, truncated := LoadProjectDocs(env, "missing"); docs == nil || len(docs) != 0 || truncated {
		t.Fatal("valid empty search must return an empty slice without overflow")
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
	if docs, truncated := LoadInstructionDocs(nil, ""); docs == nil || len(docs) != 0 || truncated {
		t.Fatal("empty user path must disable the personal doc even with a populated config root")
	}
}

func requireUserDoc(t *testing.T, path string) ProjectDoc {
	t.Helper()
	doc, ok := LoadUserDoc(path)
	if !ok || doc.Path == "" {
		t.Fatalf("missing personal document for %q", path)
	}
	return doc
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

	t.Run("same file in both scopes and repeated provider names", func(t *testing.T) {
		path := filepath.Join(root, UserDocFile)
		writeTestFile(t, filepath.Join(root, "extra"), "other")
		want := []ProjectDoc{{Path: requireUserDoc(t, path).Path, Content: "ROOT\n"}, docs[1], {Path: "extra", Content: "other"}, docs[1]}
		got, truncated := LoadInstructionDocs(env, path, UserDocFile, " ", " extra ", UserDocFile)
		if truncated || !slices.Equal(got, want) {
			t.Fatalf("repeated inputs: docs = %+v, truncated = %t", got, truncated)
		}
		body := strings.Repeat("x", 32_769)
		writeTestFile(t, path, body)
		if raw := requireUserDoc(t, path); raw.Content != body {
			t.Fatal("the standalone loader must read the entire file")
		}
		personal, personalCut := LoadInstructionDocs(nil, path)
		project, projectCut := LoadProjectDocs(env, UserDocFile)
		both, bothCut := LoadInstructionDocs(env, path, UserDocFile)
		if !personalCut || !projectCut || !bothCut || len(both) != 2 || !slices.Equal(personal, both[:1]) || !slices.Equal(project, both[1:]) {
			t.Fatal("combined overflow must preserve each independently truncated document")
		}
		if both[0].Content == both[1].Content {
			t.Fatal("identical input must have distinct markers in the two scopes")
		}
	})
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
	path := workspace.PersonalDocPath(sess.cfg.AgentsDocPath, UserDocFile)
	if path == "" {
		t.Fatal("default AgentsDocPath resolves to no path, want an isolated path")
	}
	if _, ok := LoadUserDoc(path); ok {
		t.Fatalf("default AgentsDocPath %q loads a personal doc, want an absent one", sess.cfg.AgentsDocPath)
	}
	for _, doc := range sess.projectDocs {
		if doc.Content == "AMBIENT\n" {
			t.Fatalf("cached project docs contain the ambient personal doc: %+v", sess.projectDocs)
		}
	}
}
