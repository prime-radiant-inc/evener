package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A filesystem-root workspace contains every absolute path. The containment
// check once built the prefix "//" and so rejected every child of "/".
func TestEnsureUnderRootFilesystemRootContainsChildren(t *testing.T) {
	env := NewLocalExecutionEnvironment("/")
	for _, path := range []string{"/", "/etc", "/etc/hosts"} {
		if err := env.ensureUnderRoot(path); err != nil {
			t.Errorf("ensureUnderRoot(%q) under root %q = %v, want nil", path, env.RootDir, err)
		}
	}
}

// A path that does not exist yet resolves through its nearest existing
// ancestor. A path that exists but does not resolve has no known location, so
// it is not under the root.
func TestResolveUnderRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	linkedRoot := filepath.Join(base, "linked-root")
	for _, dir := range []string{filepath.Join(root, "docs"), outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(root, "docs", "plan.md"), filepath.Join(outside, "plan.md")} {
		if err := os.WriteFile(file, []byte("plan"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		linkedRoot:                         root,
		filepath.Join(root, "latest.md"):   filepath.Join("docs", "plan.md"),
		filepath.Join(root, "docs-link"):   "docs",
		filepath.Join(root, "broken"):      "missing.md",
		filepath.Join(root, "loop"):        "loop",
		filepath.Join(root, "elsewhere"):   outside,
		filepath.Join(root, "broken-away"): filepath.Join(outside, "missing"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	for _, spelling := range []string{root, linkedRoot} {
		env := NewLocalExecutionEnvironment(spelling)
		for _, tc := range []struct{ path, want string }{
			{"", ""},
			{"docs/plan.md", "docs/plan.md"},
			{"latest.md", "docs/plan.md"},
			{"new.md", "new.md"},
			{"new/dir/file.md", "new/dir/file.md"},
			{"docs-link/new.md", "docs/new.md"},
		} {
			got, err := env.ResolveUnderRoot(filepath.Join(spelling, tc.path))
			if want := filepath.Join(root, tc.want); err != nil || got != want {
				t.Errorf("root %q: ResolveUnderRoot(%q) = %q, %v; want %q", spelling, tc.path, got, err, want)
			}
		}
		for _, path := range []string{"broken", "broken/new.md", "loop", "broken-away", "broken-away/new.md"} {
			if got, err := env.ResolveUnderRoot(filepath.Join(spelling, path)); !errors.Is(err, ErrUnresolvedPath) {
				t.Errorf("root %q: ResolveUnderRoot(%q) = %q, %v; want ErrUnresolvedPath", spelling, path, got, err)
			}
		}
		for _, path := range []string{"elsewhere", "elsewhere/plan.md", "elsewhere/new.md", "../outside/plan.md"} {
			if got, err := env.ResolveUnderRoot(filepath.Join(spelling, path)); err == nil || errors.Is(err, ErrUnresolvedPath) {
				t.Errorf("root %q: ResolveUnderRoot(%q) = %q, %v; want a refusal other than ErrUnresolvedPath", spelling, path, got, err)
			}
		}
	}

	missingRoot := NewLocalExecutionEnvironment(filepath.Join(linkedRoot, "later"))
	got, err := missingRoot.ResolveUnderRoot(filepath.Join(linkedRoot, "later", "new.md"))
	if want := filepath.Join(root, "later", "new.md"); err != nil || got != want {
		t.Errorf("root not created yet: got %q, %v; want %q", got, err, want)
	}
}
