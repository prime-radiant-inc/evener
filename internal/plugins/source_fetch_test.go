package plugins

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// A relative source is copied from the marketplace clone, and its sha is the
// id of the tree the clone holds at the plugin's folder.
func TestFetchPluginSource_RelativeCopiesFromMarketplace(t *testing.T) {
	mktRoot := t.TempDir()
	// a plugin living at <mktRoot>/plugins/widget
	writePlugin(t, filepath.Join(mktRoot, "plugins", "widget"), "widget", nil)
	makeGitRepo(t, mktRoot, "README.md", "mkt")
	gittest.Run(t, mktRoot, "commit", "--allow-empty", "-qm", "elsewhere")
	folderTree := gittest.Run(t, mktRoot, "rev-parse", "HEAD:plugins/widget")

	dst := filepath.Join(t.TempDir(), "out")
	sha, err := fetchPluginSource(context.Background(),
		Source{Kind: SourceDirectory, Path: "./plugins/widget", Rel: true}, mktRoot, dst)
	if err != nil {
		t.Fatalf("fetchPluginSource: %v", err)
	}
	if sha != folderTree {
		t.Errorf("relative source sha = %q, want the folder's tree %q", sha, folderTree)
	}
	if _, err := os.Stat(filepath.Join(dst, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("plugin.json not copied: %v", err)
	}
}

// A plugin source that cannot be fetched fails without leaving anything where
// the plugin was to land, including the scratch clone a git-subdir fetch
// works in: a repository that is not there, a folder the repository does not
// have, and a kind of source the store does not fetch.
func TestFetchPluginSource_AFailedFetchLeavesNothingBehind(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "repo")
	makeGitRepo(t, repo, "README.md", "no plugin folder here")
	for _, test := range []struct {
		name string
		src  Source
	}{
		{"git-subdir of a repository that is not there", Source{Kind: SourceGitSubdir, URL: filepath.Join(t.TempDir(), "missing"), Path: "plugin"}},
		{"git-subdir folder the repository does not have", Source{Kind: SourceGitSubdir, URL: repo, Path: "plugin"}},
		{"unsupported kind", Source{Kind: "bad"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "dst")
			if sha, err := fetchPluginSource(context.Background(), test.src, "", dst); err == nil {
				t.Fatalf("fetchPluginSource succeeded with %q", sha)
			}
			for _, leftover := range []string{dst, dst + ".clone"} {
				if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
					t.Fatalf("a failed fetch left %s: %v", leftover, err)
				}
			}
		})
	}
}

// A clone with no commit has no revision to record, so it is a failed fetch
// and never an installed plugin with an unknown version.
func TestFetchPluginSource_ARepositoryWithNoCommitFails(t *testing.T) {
	skipWithoutGit(t)
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--quiet")
	if sha, err := fetchPluginSource(context.Background(), Source{Kind: SourceURL, URL: repo}, "", filepath.Join(t.TempDir(), "dst")); err == nil {
		t.Fatalf("fetchPluginSource succeeded with revision %q", sha)
	}
}

// A marketplace whose clone fails has no directory to read a catalog from.
func TestFetchMarketplaceContainer_AFailedCloneIsReported(t *testing.T) {
	skipWithoutGit(t)
	missing := filepath.Join(t.TempDir(), "missing")
	for _, src := range []Source{
		{Kind: SourceURL, URL: missing},
		{Kind: SourceGitSubdir, URL: missing, Path: "marketplace"},
	} {
		dir, err := NewManager(t.TempDir()).fetchMarketplaceContainer(context.Background(), src, filepath.Join(t.TempDir(), "dst"))
		if err == nil || dir != "" {
			t.Errorf("%s: fetchMarketplaceContainer = %q, %v, want an error and no directory", src.Kind, dir, err)
		}
	}
}

// removeGitMetadata fails, rather than reporting the work tree clean, when it
// cannot look at the entry.
func TestRemoveGitMetadata_FailsWhenTheEntryCannotBeInspected(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	testfs.WriteFile(t, file, "x")
	if err := removeGitMetadata(file); err == nil {
		t.Fatal("removeGitMetadata succeeded below a regular file")
	}
}
