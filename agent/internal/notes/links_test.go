package notes

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
)

func TestBarePercentFilenamePreserved(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "report%23final.md")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	want := (&url.URL{Scheme: "file", Path: path}).String()
	control, err := canonicalSessionURL(want, root)
	if err != nil || control != want {
		t.Fatalf("file URL control: %q, %v", control, err)
	}
	got, err := canonicalSessionURL("report%23final.md", root)
	if err != nil || got != want {
		t.Fatalf("bare path: %q, %v; want %q", got, err, want)
	}
}

func TestCanonicalURLLiteralPercentControls(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, name := range []string{"report%2Ffinal.md", "report%25final.md"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			want := (&url.URL{Scheme: "file", Path: path}).String()
			for _, input := range []string{name, path, want} {
				got, err := canonicalSessionURL(input, root)
				if err != nil || got != want {
					t.Fatalf("input %q: got %q, %v; want %q", input, got, err, want)
				}
			}
		})
	}
}

func TestCanonicalURLEncodedTraversalControls(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "scope")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	base := (&url.URL{Scheme: "file", Path: root}).String()
	for _, suffix := range []string{"/%2e%2e/outside.md", "/..%2Foutside.md", "/%2e%2e%2foutside.md"} {
		input := base + suffix
		parsed, err := url.Parse(input)
		if err != nil || filepath.Clean(parsed.Path) != outside {
			t.Fatalf("invalid traversal control %q: %v, %v", input, parsed, err)
		}
		if got, err := canonicalSessionURL(input, root); !errors.Is(err, errOutsideSessionScope) {
			t.Fatalf("encoded traversal %q: got %q, %v", input, got, err)
		}
	}
}

// The hub's document routes serve three roots: the session working directory,
// its retained artifacts directory, and its named scratch directory. A file
// link inside any of them registers, while a path outside every root — even
// one reached through .. or a symlink — is refused.
func TestCanonicalSessionURLServedRoots(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cwd := filepath.Join(base, "work")
	artifacts := filepath.Join(base, "artifacts")
	scratch := filepath.Join(base, "scratch")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{cwd, artifacts, scratch, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{
		filepath.Join(cwd, "work.md"),
		filepath.Join(cwd, "docs", "plan.md"),
		filepath.Join(artifacts, "report.md"),
		filepath.Join(scratch, "shot.png"),
		filepath.Join(outside, "secret.md"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{
		filepath.Join(cwd, "escape.md"),
		filepath.Join(artifacts, "escape.md"),
		filepath.Join(scratch, "escape.md"),
	} {
		if err := os.Symlink(filepath.Join(outside, "secret.md"), link); err != nil {
			t.Fatal(err)
		}
	}
	insideArtifactsLink := filepath.Join(artifacts, "latest.md")
	if err := os.Symlink(filepath.Join(artifacts, "report.md"), insideArtifactsLink); err != nil {
		t.Fatal(err)
	}
	brokenLink := filepath.Join(cwd, "broken.md")
	if err := os.Symlink("missing.md", brokenLink); err != nil {
		t.Fatal(err)
	}
	artifactsAlias := filepath.Join(base, "artifacts-alias")
	if err := os.Symlink(artifacts, artifactsAlias); err != nil {
		t.Fatal(err)
	}
	fileURL := func(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

	accepted := []struct {
		name, input, want string
	}{
		{"cwd file URL", fileURL(filepath.Join(cwd, "work.md")), fileURL(filepath.Join(cwd, "work.md"))},
		{"cwd bare path", "docs/plan.md", fileURL(filepath.Join(cwd, "docs", "plan.md"))},
		{"artifacts file URL", fileURL(filepath.Join(artifacts, "report.md")), fileURL(filepath.Join(artifacts, "report.md"))},
		{"artifacts absolute bare path", filepath.Join(artifacts, "report.md"), fileURL(filepath.Join(artifacts, "report.md"))},
		{"scratch file URL", fileURL(filepath.Join(scratch, "shot.png")), fileURL(filepath.Join(scratch, "shot.png"))},
		{"symlink staying inside artifacts", fileURL(insideArtifactsLink), fileURL(insideArtifactsLink)},
		{"file not created yet", "docs/later/new.md", fileURL(filepath.Join(cwd, "docs", "later", "new.md"))},
		{"alias to a file not created yet rebases", fileURL(filepath.Join(artifactsAlias, "new.md")), fileURL(filepath.Join(artifacts, "new.md"))},
		{"alias outside the advertised root rebases", fileURL(filepath.Join(artifactsAlias, "report.md")), fileURL(filepath.Join(artifacts, "report.md"))},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			got, err := canonicalSessionURL(tc.input, cwd, artifacts, scratch)
			if err != nil {
				t.Fatalf("canonicalSessionURL(%q) = %q, %v; want success", tc.input, got, err)
			}
			if got != tc.want {
				t.Fatalf("canonicalSessionURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}

	refused := []struct {
		name, input string
	}{
		{"outside every root", fileURL(filepath.Join(outside, "secret.md"))},
		{"sibling path sharing an artifacts prefix", fileURL(filepath.Join(base, "artifacts-evil", "report.md"))},
		{"dotdot from cwd", fileURL(cwd) + "/../outside/secret.md"},
		{"dotdot from artifacts", fileURL(artifacts) + "/../outside/secret.md"},
		{"encoded dotdot from artifacts", fileURL(artifacts) + "/%2e%2e/outside/secret.md"},
		{"dotdot from scratch", fileURL(scratch) + "/../outside/secret.md"},
		{"symlink escape from cwd", fileURL(filepath.Join(cwd, "escape.md"))},
		{"symlink escape from artifacts", fileURL(filepath.Join(artifacts, "escape.md"))},
		{"symlink escape from scratch", fileURL(filepath.Join(scratch, "escape.md"))},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			got, err := canonicalSessionURL(tc.input, cwd, artifacts, scratch)
			if !errors.Is(err, errOutsideSessionScope) {
				t.Fatalf("canonicalSessionURL(%q) = %q, %v; want an out-of-scope refusal", tc.input, got, err)
			}
		})
	}
	for _, input := range []string{"broken.md", fileURL(brokenLink), "broken.md/new.md"} {
		if got, err := canonicalSessionURL(input, cwd, artifacts, scratch); !errors.Is(err, execenv.ErrUnresolvedPath) {
			t.Errorf("canonicalSessionURL(%q) = %q, %v; want ErrUnresolvedPath", input, got, err)
		}
	}
	if got, err := canonicalSessionURL("docs/plan.md", "", artifacts, scratch); err == nil {
		t.Fatalf("relative path without cwd = %q; want refusal", got)
	}
}
