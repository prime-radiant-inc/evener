package plugins

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
)

const sourceMetadataMarker = "synthetic-source-metadata-marker"

func addSourceMarker(t *testing.T, repo string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"),
		[]byte("[core]\n\trepositoryformatversion = 0\n# "+sourceMetadataMarker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeSourceCatalog(t *testing.T, marketRepo, plugin, sourceJSON string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(marketRepo, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"` + plugin + `","source":` + sourceJSON + `}]}`
	if err := os.WriteFile(filepath.Join(marketRepo, ".claude-plugin", "marketplace.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, marketRepo, "README.md", "market")
}

func cacheContains(t *testing.T, root, needle string) bool {
	t.Helper()
	found := false
	walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && bytes.Contains(data, []byte(needle)) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	// An absent root means the refused install never published anything. Any
	// other error means the scan itself failed, which must not read as absent.
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		t.Fatalf("walking %s: %v", root, walkErr)
	}
	return found
}

func TestInstallRejectsGitMetadataSourceSelections(t *testing.T) {
	skipWithoutGit(t)
	root := t.TempDir()
	pluginRepo := filepath.Join(root, "plugin-repo")
	makeGitRepo(t, pluginRepo, "README.md", "plugin")
	addSourceMarker(t, pluginRepo)

	cases := []struct {
		name   string
		source string
	}{
		{name: "relative metadata", source: `"./.git"`},
		{name: "git subdir metadata", source: `{"source":"git-subdir","url":"` + pluginRepo + `","path":".git"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			marketRepo := filepath.Join(root, "market-"+tc.name)
			writeSourceCatalog(t, marketRepo, "widget", tc.source)
			m := NewManager(t.TempDir())
			ctx := context.Background()
			if _, err := m.AddMarketplace(ctx, "", Source{Kind: SourceURL, URL: marketRepo}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(m.marketplacesDir(), "acme", ".git", "config"), []byte("# "+sourceMetadataMarker+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Install(ctx, "widget", "acme"); err == nil {
				t.Fatal("a source selecting Git metadata installed successfully")
			}
			if cacheContains(t, m.cacheDir(), sourceMetadataMarker) {
				t.Fatal("source Git metadata was published into the content root")
			}
			items, err := m.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 0 {
				t.Fatalf("a refused source selection was registered: %+v", items)
			}
		})
	}
}

// TestInstallAllowsPluginTreeThatLooksLikeGitAdministration pins that plugin
// content is judged by where it sits, not by what it is named: an ordinary
// plugin folder holding HEAD, config and objects files installs whole.
func TestInstallAllowsPluginTreeThatLooksLikeGitAdministration(t *testing.T) {
	skipWithoutGit(t)
	marketRepo := filepath.Join(t.TempDir(), "market")
	files := map[string]string{
		"HEAD":              "ref: refs/heads/main\n",
		"config":            "[core]\nordinary plugin file\n",
		"objects/info/note": "ordinary plugin bytes",
	}
	writePlugin(t, filepath.Join(marketRepo, "plugins", "widget"), "widget", files)
	writeSourceCatalog(t, marketRepo, "widget", `"./plugins/widget"`)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})

	entry, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("an ordinary plugin tree with Git-like names was refused: %v", err)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(entry.InstallPath, rel))
		if err != nil || string(got) != want {
			t.Fatalf("published %s = %q, %v; want %q", rel, got, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(entry.InstallPath, ".git")); !os.IsNotExist(err) {
		t.Fatalf("published tree carries .git: %v", err)
	}
}

func setAmbientRepositorySelection(t *testing.T, unrelated string) {
	t.Helper()
	for name, value := range map[string]string{
		"GIT_DIR":                          filepath.Join(unrelated, ".git"),
		"GIT_WORK_TREE":                    unrelated,
		"GIT_COMMON_DIR":                   filepath.Join(unrelated, ".git"),
		"GIT_INDEX_FILE":                   filepath.Join(unrelated, "index"),
		"GIT_OBJECT_DIRECTORY":             filepath.Join(unrelated, ".git", "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": filepath.Join(unrelated, ".git", "objects"),
		"GIT_CEILING_DIRECTORIES":          unrelated,
		"GIT_DISCOVERY_ACROSS_FILESYSTEM":  "1",
	} {
		t.Setenv(name, value)
	}
}

func TestAmbientRepositorySelectionDoesNotBreakNormalInstall(t *testing.T) {
	skipWithoutGit(t)
	root := t.TempDir()
	pluginRepo := filepath.Join(root, "plugin")
	makeGitRepo(t, pluginRepo, "README.md", "plugin")
	writePlugin(t, pluginRepo, "widget", map[string]string{"resources/companion.txt": "companion"})
	gittest.Run(t, pluginRepo, "add", ".")
	gittest.Run(t, pluginRepo, "commit", "-qm", "manifest")
	marketRepo := filepath.Join(root, "market")
	writeURLCatalog(t, marketRepo, "widget", pluginRepo, "")
	makeGitRepo(t, marketRepo, "README.md", "market")
	unrelated := filepath.Join(root, "unrelated")
	makeGitRepo(t, unrelated, "README.md", "unrelated")
	m, ctx := newManagerCtx(t)
	if _, err := m.AddMarketplace(ctx, "", Source{Kind: SourceURL, URL: marketRepo}); err != nil {
		t.Fatal(err)
	}
	setAmbientRepositorySelection(t, unrelated)
	entry, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("ambient repository selection broke a normal install: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(entry.InstallPath, "resources", "companion.txt")); err != nil || string(got) != "companion" {
		t.Fatalf("normal installed content = %q, %v", got, err)
	}
}
