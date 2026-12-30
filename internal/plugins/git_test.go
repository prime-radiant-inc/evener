package plugins

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// makeGitRepo initialises a git repo at dir with one file and returns its HEAD sha.
func makeGitRepo(t *testing.T, dir string, file, content string) string {
	t.Helper()
	skipWithoutGit(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-q", "-m", "init")
	return gittest.Run(t, dir, "rev-parse", "HEAD")
}

func TestGitClone_CopiesRepoAtSha(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	sha := makeGitRepo(t, src, "plugin.txt", "hello")

	dst := filepath.Join(t.TempDir(), "dst")
	if err := gitClone(context.Background(), src, dst, "", sha); err != nil {
		t.Fatalf("gitClone: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dst, "plugin.txt"))
	if err != nil || string(b) != "hello" {
		t.Fatalf("cloned file = %q, err %v", b, err)
	}
	got, err := gitHeadSHA(context.Background(), dst)
	if err != nil || got != sha {
		t.Fatalf("HEAD = %q err %v, want %q", got, err, sha)
	}
}

func TestGitRefNamesBranch_IgnoresATagInTheBranchNamespace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "src")
	makeGitRepo(t, dir, "file.txt", "hello")
	gittest.Run(t, dir, "tag", "refs/heads/x")

	branch, err := gitRefNamesBranch(context.Background(), dir, "x")
	if err != nil {
		t.Fatal(err)
	}
	if branch {
		t.Fatal("a tag named refs/heads/x is not a local branch")
	}
}

func TestGitClone_ShaPinIsNotShadowedByATag(t *testing.T) {
	skipWithoutGit(t)
	src := filepath.Join(t.TempDir(), "src")
	first := makeGitRepo(t, src, "file.txt", "v1")
	short := first[:7]
	if err := os.WriteFile(filepath.Join(src, "file.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src, "commit", "-qam", "v2")
	gittest.Run(t, src, "tag", short)

	dst := filepath.Join(t.TempDir(), "dst")
	if err := gitClone(context.Background(), src, dst, "", short); err != nil {
		t.Fatalf("gitClone: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v1" {
		t.Fatalf("cloned file = %q, want the pinned commit's v1", got)
	}
}

func TestGitSparseClone_ShaPinIsNotShadowedByATag(t *testing.T) {
	skipWithoutGit(t)
	src := filepath.Join(t.TempDir(), "src")
	makeGitRepo(t, src, "README.md", "root")
	if err := os.MkdirAll(filepath.Join(src, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "plugins", "plugin.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src, "add", "plugins")
	gittest.Run(t, src, "commit", "-qm", "v1")
	first := gittest.Run(t, src, "rev-parse", "HEAD")
	short := first[:7]
	if err := os.WriteFile(filepath.Join(src, "plugins", "plugin.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src, "commit", "-qam", "v2")
	gittest.Run(t, src, "tag", short)

	dst := filepath.Join(t.TempDir(), "dst")
	if err := gitSparseClone(context.Background(), src, dst, "plugins", "", short); err != nil {
		t.Fatalf("gitSparseClone: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "plugins", "plugin.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v1" {
		t.Fatalf("cloned file = %q, want the pinned commit's v1", got)
	}
}

func TestGitClone_RejectsFlagLikeArgs(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "dst")
	if err := gitClone(context.Background(), "--upload-pack=evil", dst, "", ""); err == nil {
		t.Fatal("gitClone accepted a flag-like url; want rejection")
	}
	if err := gitClone(context.Background(), "https://example/x.git", dst, "-x", ""); err == nil {
		t.Fatal("gitClone accepted a flag-like ref; want rejection")
	}
}

func TestGitSparseClone_ChecksOutTheNamedRef(t *testing.T) {
	skipWithoutGit(t)
	src := filepath.Join(t.TempDir(), "src")
	makeGitRepo(t, src, "README.md", "root")
	testfs.WriteFile(t, filepath.Join(src, "plugins", "plugin.txt"), "v1")
	gittest.Run(t, src, "add", "plugins")
	gittest.Run(t, src, "commit", "-qm", "v1")
	gittest.Run(t, src, "tag", "release")
	testfs.WriteFile(t, filepath.Join(src, "plugins", "plugin.txt"), "v2")
	gittest.Run(t, src, "commit", "-qam", "v2")

	dst := filepath.Join(t.TempDir(), "dst")
	if err := gitSparseClone(context.Background(), src, dst, "plugins", "release", ""); err != nil {
		t.Fatalf("gitSparseClone: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "plugins", "plugin.txt"))
	if err != nil || string(got) != "v1" {
		t.Fatalf("cloned file = %q, %v; want the tagged revision's v1", got, err)
	}
}

// A clone that cannot start (no parent directory can be made, or no
// repository is there) is an error, never a half-made destination.
func TestGitClones_FailWhenTheyCannotBeMadeOrFound(t *testing.T) {
	skipWithoutGit(t)
	src := filepath.Join(t.TempDir(), "src")
	makeGitRepo(t, src, "README.md", "root")
	blocker := filepath.Join(t.TempDir(), "file")
	testfs.WriteFile(t, blocker, "x")
	missing := filepath.Join(t.TempDir(), "missing")
	clones := map[string]func(url, dst string) error{
		"clone": func(url, dst string) error { return gitClone(context.Background(), url, dst, "", "") },
		"sparse clone": func(url, dst string) error {
			return gitSparseClone(context.Background(), url, dst, "plugins", "", "")
		},
	}
	for name, clone := range clones {
		t.Run(name+" below a file", func(t *testing.T) {
			if err := clone(src, filepath.Join(blocker, "dst")); err == nil {
				t.Fatal("cloned below a regular file")
			}
		})
		t.Run(name+" of a repository that is not there", func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "dst")
			if err := clone(missing, dst); err == nil {
				t.Fatal("cloned a repository that is not there")
			}
		})
	}
}

// Every value that reaches git's argument list comes from a marketplace
// manifest, so each one that git would read as an option is refused before
// anything is run or created.
func TestGitClonesRefuseAnyArgumentThatLooksLikeAFlag(t *testing.T) {
	const flag = "--upload-pack=evil"
	for _, test := range []struct {
		name string
		call func(dst string) error
	}{
		{"clone url", func(dst string) error { return gitClone(context.Background(), flag, dst, "", "") }},
		{"clone ref", func(dst string) error { return gitClone(context.Background(), "https://example/x.git", dst, flag, "") }},
		{"clone sha", func(dst string) error { return gitClone(context.Background(), "https://example/x.git", dst, "", flag) }},
		{"sparse clone url", func(dst string) error { return gitSparseClone(context.Background(), flag, dst, "sub", "", "") }},
		{"sparse clone subdir", func(dst string) error {
			return gitSparseClone(context.Background(), "https://example/x.git", dst, flag, "", "")
		}},
		{"sparse clone ref", func(dst string) error {
			return gitSparseClone(context.Background(), "https://example/x.git", dst, "sub", flag, "")
		}},
		{"sparse clone sha", func(dst string) error {
			return gitSparseClone(context.Background(), "https://example/x.git", dst, "sub", "", flag)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "parent")
			if err := test.call(filepath.Join(parent, "dst")); err == nil {
				t.Fatal("a flag-like argument was accepted")
			}
			if _, err := os.Stat(parent); !os.IsNotExist(err) {
				t.Fatalf("the clone's parent directory was created before the argument was refused: %v", err)
			}
		})
	}
}

func TestFetchPluginSource_RejectsExtTransport(t *testing.T) {
	skipWithoutGit(t)
	marker := filepath.Join(t.TempDir(), "PWNED")
	dst := filepath.Join(t.TempDir(), "out")
	url := "ext::sh -c \"touch " + marker + "\""
	if _, err := fetchPluginSource(context.Background(), Source{Kind: SourceURL, URL: url}, "", dst); err == nil {
		t.Fatal("ext:: transport was allowed (should be blocked)")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("ext:: command executed — RCE not blocked")
	}
}

// TestGitRunsUnderTheTestProcessGitConfig pins TestMain's git isolation at the
// runner plugin materialization clones, fetches and merges through, which
// spawns git with the process environment: TestMain's gittest.IsolateProcess
// must reach it.
func TestGitRunsUnderTheTestProcessGitConfig(t *testing.T) {
	gittest.RequireIsolated(t, func(dir string, args ...string) (string, error) {
		return git(t.Context(), dir, args...)
	})
}
