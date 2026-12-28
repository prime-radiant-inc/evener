package plugins

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

const containmentSentinel = "nonsecret-outside-the-repository-sentinel"

// writeOutsideSentinel creates a file and a directory outside every
// repository under test, both carrying containmentSentinel.
func writeOutsideSentinel(t *testing.T) (file, dir string) {
	t.Helper()
	dir = t.TempDir()
	file = filepath.Join(dir, "secret.txt")
	testfs.WriteFile(t, file, containmentSentinel)
	return file, dir
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func assertNoEntry(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s was published: %v", path, err)
	}
}

// assertWarned checks that m warned about the plugin file at rel.
func assertWarned(t *testing.T, m *Manager, rel string) {
	t.Helper()
	if warned := m.Stderr.(*bytes.Buffer).String(); !strings.Contains(warned, rel) {
		t.Fatalf("no warning names the dropped link %q: %q", rel, warned)
	}
}

// TestInstallDropsLinksLeavingTheRepository runs the real marketplace clone,
// copy and publication path over a relative source whose plugin carries links
// that leave the marketplace repository, by absolute path, by relative path,
// to a file and to a directory, and into the clone's Git metadata. Each such
// link is dropped with a warning, and the rest of the plugin installs.
func TestInstallDropsLinksLeavingTheRepository(t *testing.T) {
	skipWithoutGit(t)
	outsideFile, outsideDir := writeOutsideSentinel(t)
	marketRepo := filepath.Join(t.TempDir(), "market")
	pluginDir := filepath.Join(marketRepo, "plugins", "widget")
	writePlugin(t, pluginDir, "widget", map[string]string{
		"skills/kept/SKILL.md": "---\nname: kept\ndescription: Stays.\n---\nKept.\n",
	})
	relativeOut, err := filepath.Rel(filepath.Join(pluginDir, "skills"), outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	escaping := []string{
		"skills/absolute/SKILL.md",
		"skills/relative.md",
		"skills/outside-dir",
		"companion.txt",
	}
	mustSymlink(t, outsideFile, filepath.Join(pluginDir, escaping[0]))
	mustSymlink(t, relativeOut, filepath.Join(pluginDir, escaping[1]))
	mustSymlink(t, outsideDir, filepath.Join(pluginDir, escaping[2]))
	mustSymlink(t, "../../.git/config", filepath.Join(pluginDir, escaping[3]))
	writeSourceCatalog(t, marketRepo, "widget", `"./plugins/widget"`)
	m, ctx := newManagerCtx(t)
	m.Stderr = &bytes.Buffer{}
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})
	gitConfig := filepath.Join(m.marketplacesDir(), "acme", ".git", "config")
	if err := os.WriteFile(gitConfig, []byte("# "+containmentSentinel+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	entry, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("a plugin carrying escaping links failed to install: %v", err)
	}
	for _, rel := range escaping {
		assertNoEntry(t, filepath.Join(entry.InstallPath, rel))
	}
	if cacheContains(t, m.cacheDir(), containmentSentinel) {
		t.Fatal("content from outside the repository reached the store")
	}
	for _, rel := range escaping {
		assertWarned(t, m, rel)
	}
	if _, err := os.Stat(filepath.Join(entry.InstallPath, "skills", "kept", "SKILL.md")); err != nil {
		t.Fatalf("the rest of the plugin was not installed: %v", err)
	}
}

// TestInstallKeepsLinksInsideTheRepository pins the layouts real marketplaces
// use: a tool-specific view of a skill as a directory link inside the plugin,
// and a plugin file linked to a shared file elsewhere in the marketplace
// repository. Both install, with no warning.
func TestInstallKeepsLinksInsideTheRepository(t *testing.T) {
	skipWithoutGit(t)
	marketRepo := filepath.Join(t.TempDir(), "market")
	pluginDir := filepath.Join(marketRepo, "plugins", "widget")
	writePlugin(t, pluginDir, "widget", map[string]string{
		"skills/gmail/SKILL.md": "---\nname: gmail\ndescription: Reads mail.\n---\nRead the inbox.\n",
	})
	testfs.WriteFile(t, filepath.Join(marketRepo, "shared", "common.md"), "shared guidance")
	mustSymlink(t, "../../skills/gmail", filepath.Join(pluginDir, ".agents", "skills", "gmail"))
	mustSymlink(t, "../../../shared/common.md", filepath.Join(pluginDir, "docs", "common.md"))
	writeSourceCatalog(t, marketRepo, "widget", `"./plugins/widget"`)
	m, ctx := newManagerCtx(t)
	m.Stderr = &bytes.Buffer{}
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})

	entry, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("a plugin with contained links failed to install: %v", err)
	}
	if warned := m.Stderr.(*bytes.Buffer).String(); warned != "" {
		t.Fatalf("contained links produced a warning: %q", warned)
	}
	linked, err := os.ReadFile(filepath.Join(entry.InstallPath, ".agents", "skills", "gmail", "SKILL.md"))
	if err != nil {
		t.Fatalf("reading through the published directory link: %v", err)
	}
	direct, err := os.ReadFile(filepath.Join(entry.InstallPath, "skills", "gmail", "SKILL.md"))
	if err != nil || !bytes.Equal(linked, direct) {
		t.Fatalf("the directory link does not name the published skill: %q vs %q, %v", linked, direct, err)
	}
	shared, err := os.ReadFile(filepath.Join(entry.InstallPath, "docs", "common.md"))
	if err != nil || string(shared) != "shared guidance" {
		t.Fatalf("shared repository file = %q, %v", shared, err)
	}
}

// TestSubdirectoryMarketplaceKeepsLinksIntoItsRepository pins that a
// marketplace kept in a repository's subdirectory is contained to the
// repository, not to the subdirectory: a plugin file linked to the
// repository's own top-level file installs as that file's bytes.
func TestSubdirectoryMarketplaceKeepsLinksIntoItsRepository(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "mono")
	pluginDir := filepath.Join(repo, "catalog", "plugins", "widget")
	writePlugin(t, pluginDir, "widget", nil)
	testfs.WriteFile(t, filepath.Join(repo, "LICENSE"), "license text")
	mustSymlink(t, "../../../LICENSE", filepath.Join(pluginDir, "LICENSE"))
	testfs.WriteFile(t, filepath.Join(repo, "catalog", ".claude-plugin", "marketplace.json"),
		`{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`)
	makeGitRepo(t, repo, "README.md", "mono")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceGitSubdir, URL: repo, Path: "catalog"})

	entry, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(entry.InstallPath, "LICENSE")); err != nil || string(got) != "license text" {
		t.Fatalf("file linked to the repository's top level = %q, %v", got, err)
	}
	if want := gittest.Run(t, repo, "rev-parse", "HEAD:catalog/plugins/widget"); entry.GitCommitSha != want {
		t.Fatalf("recorded revision = %q, want the plugin folder's tree %q", entry.GitCommitSha, want)
	}
}

// TestSubdirectoryMarketplaceEntriesMayNameFoldersAboveIt pins that a relative
// source in a marketplace kept in a repository's subdirectory is bounded by the
// repository: "../" may name a folder above the catalog, and upgrading follows
// it, while a path that climbs out of the repository is refused.
func TestSubdirectoryMarketplaceEntriesMayNameFoldersAboveIt(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "mono")
	writePlugin(t, repo, "widget", nil)
	testfs.WriteFile(t, filepath.Join(repo, "notes.md"), "first")
	testfs.WriteFile(t, filepath.Join(repo, "catalog", ".claude-plugin", "marketplace.json"),
		`{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"../"},{"name":"outside","source":"../../"}]}`)
	makeGitRepo(t, repo, "README.md", "mono")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceGitSubdir, URL: repo, Path: "catalog"})

	installed, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("a source inside the repository was refused: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(installed.InstallPath, "notes.md")); err != nil || string(got) != "first" {
		t.Fatalf("installed file = %q, %v", got, err)
	}
	if _, err := m.Install(ctx, "outside", "acme"); err == nil {
		t.Fatal("a source outside the repository was installed")
	}

	testfs.WriteFile(t, filepath.Join(repo, "notes.md"), "second")
	gittest.Run(t, repo, "commit", "-qam", "second")
	if err := m.RefreshMarketplace(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	upgraded, err := m.Upgrade(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("upgrading a source inside the repository was refused: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(upgraded.InstallPath, "notes.md")); err != nil || string(got) != "second" {
		t.Fatalf("upgraded file = %q, %v", got, err)
	}
}

// TestSubdirectoryFetchDropsLinksToFilesItDidNotFetch pins the limit of a
// repository-subdirectory fetch: it checks out only the selected folder and the
// files directly inside the folders above it. A link to any other file in the
// repository is dropped with a warning, and the rest of the plugin installs.
func TestSubdirectoryFetchDropsLinksToFilesItDidNotFetch(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "mono")
	pluginDir := filepath.Join(repo, "catalog", "plugins", "widget")
	writePlugin(t, pluginDir, "widget", map[string]string{"docs/own.md": "own"})
	testfs.WriteFile(t, filepath.Join(repo, "shared", "common.md"), "shared guidance")
	mustSymlink(t, "../../../../shared/common.md", filepath.Join(pluginDir, "docs", "common.md"))
	testfs.WriteFile(t, filepath.Join(repo, "catalog", ".claude-plugin", "marketplace.json"),
		`{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`)
	makeGitRepo(t, repo, "README.md", "mono")
	direct := filepath.Join(t.TempDir(), "market")
	writeSourceCatalog(t, direct, "widget", `{"source":"git-subdir","url":"`+repo+`","path":"catalog/plugins/widget"}`)

	for name, market := range map[string]Source{
		"marketplace in a subdirectory": {Kind: SourceGitSubdir, URL: repo, Path: "catalog"},
		"plugin in a subdirectory":      {Kind: SourceURL, URL: direct},
	} {
		t.Run(name, func(t *testing.T) {
			m, ctx := newManagerCtx(t)
			m.Stderr = &bytes.Buffer{}
			mustAddMarketplace(ctx, t, m, "", market)
			entry, err := m.Install(ctx, "widget", "acme")
			if err != nil {
				t.Fatalf("a plugin linked to a file that was not fetched failed to install: %v", err)
			}
			assertNoEntry(t, filepath.Join(entry.InstallPath, "docs", "common.md"))
			assertWarned(t, m, "docs/common.md")
			if got, err := os.ReadFile(filepath.Join(entry.InstallPath, "docs", "own.md")); err != nil || string(got) != "own" {
				t.Fatalf("the plugin's own file = %q, %v", got, err)
			}
		})
	}
}

// TestInstallAcceptsRootedSpellingsInsideTheRepository pins the source
// spellings that name a folder inside the clone without a leading "./": an
// empty path is the repository root, and a leading slash starts there.
func TestInstallAcceptsRootedSpellingsInsideTheRepository(t *testing.T) {
	skipWithoutGit(t)
	for _, path := range []string{"", ".", "./", "/plugins/widget"} {
		t.Run(path, func(t *testing.T) {
			marketRepo := filepath.Join(t.TempDir(), "market")
			writePlugin(t, filepath.Join(marketRepo, path), "widget", nil)
			writeSourceCatalog(t, marketRepo, "widget", `"`+path+`"`)
			m, ctx := newManagerCtx(t)
			mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})
			if _, err := m.Install(ctx, "widget", "acme"); err != nil {
				t.Fatalf("source %q was refused: %v", path, err)
			}
		})
	}
}

// TestInstallRefusesLinkedPluginFolder pins that a relative source must name a
// real folder. The revision recorded for a link is the link's own id, which
// does not move when the folder behind it changes, so such a plugin would
// never update.
func TestInstallRefusesLinkedPluginFolder(t *testing.T) {
	skipWithoutGit(t)
	marketRepo := filepath.Join(t.TempDir(), "market")
	writePlugin(t, filepath.Join(marketRepo, "src", "widget"), "widget", nil)
	mustSymlink(t, "../src/widget", filepath.Join(marketRepo, "plugins", "widget"))
	writeSourceCatalog(t, marketRepo, "widget", `"./plugins/widget"`)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})

	if entry, err := m.Install(ctx, "widget", "acme"); err == nil {
		t.Fatalf("a linked plugin folder installed at revision %q, which cannot track its contents", entry.GitCommitSha)
	}
}

// TestInstallDropsClonedLinksLeavingThePlugin covers a plugin fetched as its
// own repository: a committed link that leaves the clone is dropped with a
// warning, and a link inside it is kept.
func TestInstallDropsClonedLinksLeavingThePlugin(t *testing.T) {
	skipWithoutGit(t)
	outsideFile, _ := writeOutsideSentinel(t)
	root := t.TempDir()
	pluginRepo := filepath.Join(root, "plugin")
	writePlugin(t, pluginRepo, "widget", map[string]string{"docs/guide.md": "guide"})
	mustSymlink(t, outsideFile, filepath.Join(pluginRepo, "skills", "leak", "SKILL.md"))
	mustSymlink(t, "docs/guide.md", filepath.Join(pluginRepo, "guide-link"))
	makeGitRepo(t, pluginRepo, "README.md", "plugin")
	marketRepo := filepath.Join(root, "market")
	writeURLCatalog(t, marketRepo, "widget", pluginRepo, "")
	makeGitRepo(t, marketRepo, "README.md", "market")
	m, ctx := newManagerCtx(t)
	m.Stderr = &bytes.Buffer{}
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})

	entry, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("a cloned plugin carrying an escaping link failed to install: %v", err)
	}
	assertNoEntry(t, filepath.Join(entry.InstallPath, "skills", "leak", "SKILL.md"))
	assertWarned(t, m, "skills/leak/SKILL.md")
	if got, err := os.ReadFile(filepath.Join(entry.InstallPath, "guide-link")); err != nil || string(got) != "guide" {
		t.Fatalf("contained link in the clone = %q, %v", got, err)
	}
}

// TestLinkRuleAppliesFromTheNextUpgrade pins that a plugin already installed
// with a link leaving it is left alone while its source is unchanged, and that
// the next update publishes a revision without the link and leaves the earlier
// revision as it was.
func TestLinkRuleAppliesFromTheNextUpgrade(t *testing.T) {
	skipWithoutGit(t)
	outsideFile, _ := writeOutsideSentinel(t)
	marketRepo := filepath.Join(t.TempDir(), "market")
	pluginDir := filepath.Join(marketRepo, "plugins", "widget")
	writePlugin(t, pluginDir, "widget", nil)
	mustSymlink(t, outsideFile, filepath.Join(pluginDir, "companion.txt"))
	writeSourceCatalog(t, marketRepo, "widget", `"./plugins/widget"`)
	m, ctx := newManagerCtx(t)
	m.Stderr = &bytes.Buffer{}
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})
	installed, err := m.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatal(err)
	}
	m.Stderr = &bytes.Buffer{}
	existingLink := filepath.Join(installed.InstallPath, "companion.txt")
	mustSymlink(t, outsideFile, existingLink)

	unchanged, err := m.Upgrade(ctx, "widget", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.InstallPath != installed.InstallPath {
		t.Fatalf("an unchanged source republished the plugin at %q", unchanged.InstallPath)
	}
	if target, err := os.Readlink(existingLink); err != nil || target != outsideFile {
		t.Fatalf("installed link = %q, %v; want it left alone", target, err)
	}

	testfs.WriteFile(t, filepath.Join(pluginDir, "docs", "new.md"), "new")
	gittest.Run(t, marketRepo, "add", ".")
	gittest.Run(t, marketRepo, "commit", "-q", "-m", "update")
	if err := m.RefreshMarketplace(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	upgraded, err := m.Upgrade(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("a plugin carrying an escaping link failed to update: %v", err)
	}
	if _, err := os.Stat(filepath.Join(upgraded.InstallPath, "docs", "new.md")); err != nil {
		t.Fatalf("the update was not published: %v", err)
	}
	assertNoEntry(t, filepath.Join(upgraded.InstallPath, "companion.txt"))
	assertWarned(t, m, "companion.txt")
	if target, err := os.Readlink(existingLink); err != nil || target != outsideFile {
		t.Fatalf("earlier revision's link = %q, %v; want it left alone", target, err)
	}
}

// TestInstallRefusesCatalogSourcesOutsideTheirRepository pins that a catalog
// entry cannot select plugin content outside the marketplace that declared
// it. The entry is refused, nothing is published or registered, and the
// marketplace stays usable for its other plugins.
func TestInstallRefusesCatalogSourcesOutsideTheirRepository(t *testing.T) {
	skipWithoutGit(t)
	_, outsideDir := writeOutsideSentinel(t)
	writePlugin(t, outsideDir, "widget", nil)
	for _, tc := range []struct {
		name   string
		source func(marketRepo string) string
	}{
		{"relative path above the marketplace", func(marketRepo string) string {
			rel, err := filepath.Rel(marketRepo, outsideDir)
			if err != nil {
				t.Fatal(err)
			}
			return `"./` + filepath.ToSlash(rel) + `"`
		}},
		{"absolute relative-form path", func(string) string {
			return `{"source":"directory","path":"` + outsideDir + `","rel":true}`
		}},
		{"directory from a remote marketplace", func(string) string {
			return `{"source":"directory","path":"` + outsideDir + `"}`
		}},
		{"git-subdir path above its clone", func(marketRepo string) string {
			return `{"source":"git-subdir","url":"` + marketRepo + `","path":"../outside"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marketRepo := filepath.Join(t.TempDir(), "market")
			writePlugin(t, filepath.Join(marketRepo, "plugins", "good"), "good", nil)
			if err := os.MkdirAll(filepath.Join(marketRepo, ".claude-plugin"), 0o755); err != nil {
				t.Fatal(err)
			}
			body := `{"name":"acme","owner":{"name":"o"},"plugins":[` +
				`{"name":"widget","source":` + tc.source(marketRepo) + `},` +
				`{"name":"good","source":"./plugins/good"}]}`
			testfs.WriteFile(t, filepath.Join(marketRepo, ".claude-plugin", "marketplace.json"), body)
			makeGitRepo(t, marketRepo, "README.md", "market")
			testfs.WriteFile(t, filepath.Join(outsideDir, "skills", "x", "SKILL.md"), containmentSentinel)
			m, ctx := newManagerCtx(t)
			mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: marketRepo})

			if entry, err := m.Install(ctx, "widget", "acme"); err == nil {
				t.Fatalf("a source outside the marketplace installed: %+v", entry)
			}
			if cacheContains(t, m.cacheDir(), containmentSentinel) {
				t.Fatal("content outside the marketplace reached the store")
			}
			if _, err := m.Install(ctx, "good", "acme"); err != nil {
				t.Fatalf("the marketplace's contained plugin failed to install: %v", err)
			}
		})
	}
}

// TestDirectoryMarketplaceServesLocalEntriesInPlace pins that a marketplace
// the user keeps on this machine may name plugin folders anywhere on it: a
// relative entry beside the marketplace directory and an absolute directory
// entry are both served in place.
func TestDirectoryMarketplaceServesLocalEntriesInPlace(t *testing.T) {
	_, outsideDir := writeOutsideSentinel(t)
	writePlugin(t, outsideDir, "widget", nil)
	dir := filepath.Join(t.TempDir(), "local")
	rel, err := filepath.Rel(dir, outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"name":"local","owner":{"name":"o"},"plugins":[` +
		`{"name":"widget","source":"./` + filepath.ToSlash(rel) + `"},` +
		`{"name":"elsewhere","source":{"source":"directory","path":"` + outsideDir + `"}}]}`
	testfs.WriteFile(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"), body)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})

	for _, name := range []string{"widget", "elsewhere"} {
		entry, err := m.Install(ctx, name, "local")
		if err != nil {
			t.Fatalf("%s: a local entry of a directory marketplace was refused: %v", name, err)
		}
		if filepath.Clean(entry.InstallPath) != filepath.Clean(outsideDir) {
			t.Fatalf("%s: served from %q, want %q in place", name, entry.InstallPath, outsideDir)
		}
	}
}

// TestCopyTreeReportsMissingSource pins that a source folder absent from its
// repository fails the copy as not found, not as a containment refusal.
func TestCopyTreeReportsMissingSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	err := copyTree(root, filepath.Join(root, "missing"), filepath.Join(t.TempDir(), "copied"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("copyTree(missing source) = %v, want not-exist", err)
	}
}

// TestCopyTreeRefusesASourceItMayNotCopyFrom pins copyTree's own check, which
// holds even when the caller's path check let a source through: only a real
// directory that resolves inside the repository is copied, and a refusal
// creates nothing at the destination.
func TestCopyTreeRefusesASourceItMayNotCopyFrom(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		source func(t *testing.T, root string) string
	}{
		{"a file", func(t *testing.T, root string) string {
			path := filepath.Join(root, "plugin.txt")
			testfs.WriteFile(t, path, "x")
			return path
		}},
		{"a directory outside the repository", func(t *testing.T, root string) string {
			_, outside := writeOutsideSentinel(t)
			return outside
		}},
		{"a link to a directory outside the repository", func(t *testing.T, root string) string {
			_, outside := writeOutsideSentinel(t)
			link := filepath.Join(root, "plugins", "widget")
			mustSymlink(t, outside, link)
			return link
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dst := filepath.Join(t.TempDir(), "copied")
			if err := copyTree(root, test.source(t, root), dst); err == nil {
				t.Fatal("copyTree accepted a source it may not copy from")
			}
			assertNoEntry(t, dst)
		})
	}
}

// TestCopyTreeFailsOnADestinationItCannotUse pins that a copy never replaces
// what is already at the destination: a destination that is a file cannot
// receive a tree, and a directory sitting where a file belongs is not
// overwritten.
func TestCopyTreeFailsOnADestinationItCannotUse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testfs.WriteFile(t, filepath.Join(root, "file"), "from the source")

	asFile := filepath.Join(t.TempDir(), "dst")
	testfs.WriteFile(t, asFile, "was here")
	if err := copyTree(root, root, asFile); err == nil {
		t.Fatal("a destination that is a file was accepted as a directory")
	}
	if got, err := os.ReadFile(asFile); err != nil || string(got) != "was here" {
		t.Fatalf("the destination file changed: %q, %v", got, err)
	}

	dst := t.TempDir()
	if err := os.Mkdir(filepath.Join(dst, "file"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(root, root, dst); err == nil {
		t.Fatal("a directory where a file belongs was overwritten")
	}
	if info, err := os.Lstat(filepath.Join(dst, "file")); err != nil || !info.IsDir() {
		t.Fatalf("the directory at the destination was replaced: %v, %v", info, err)
	}
}

// TestCopyTreeKeepsALinkToNowhereAsALinkAndTheAuditDropsIt pins that a link
// whose target does not exist is never followed or given content: it is
// copied as the link it is, and the audit that follows removes it.
func TestCopyTreeKeepsALinkToNowhereAsALinkAndTheAuditDropsIt(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	mustSymlink(t, filepath.Join(src, "missing"), filepath.Join(src, "link"))
	dst := filepath.Join(t.TempDir(), "copied")
	if err := copyTree(src, src, dst); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(dst, "link")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link to nowhere was not copied as a link: %v, %v", info, err)
	}
	dropped, err := auditPluginContent(dst)
	if err != nil || len(dropped) != 1 || dropped[0] != "link" {
		t.Fatalf("audit dropped %v, %v; want the link to nowhere", dropped, err)
	}
	assertNoEntry(t, filepath.Join(dst, "link"))
}

// TestResolveCatalogSourceKeepsFetchedPathsInTheirRepository pins the check on
// its own: Git refuses many of these paths too, so an install that fails does
// not show which of the two refused it.
func TestResolveCatalogSourceKeepsFetchedPathsInTheirRepository(t *testing.T) {
	t.Parallel()
	fetched := MarketplaceRef{Source: Source{Kind: SourceURL}, InstallLocation: "clone"}
	for _, tc := range []struct {
		path    string
		refused bool
	}{
		{"", false},
		{"./plugins/widget", false},
		{"/plugins/widget", false},
		{"plugins/../widget", false},
		{"..", true},
		{"../outside", true},
		{"plugins/../../outside", true},
		{".git", true},
		{"plugins/.GIT/widget", true},
	} {
		for _, src := range []Source{
			{Rel: true, Path: tc.path},
			{Kind: SourceGitSubdir, URL: "repo", Path: tc.path},
		} {
			inPlace, err := resolveCatalogSource(fetched, src)
			if (err != nil) != tc.refused || inPlace != "" {
				t.Errorf("resolveCatalogSource(%+v) = %q, %v; want refused %v", src, inPlace, err, tc.refused)
			}
		}
	}
}
