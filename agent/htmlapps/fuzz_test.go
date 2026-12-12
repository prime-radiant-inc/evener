package htmlapps

import (
	"path/filepath"
	"strings"
	"testing"
)

// FuzzDisplayPath pins validPath's invariants for model-supplied display
// paths: anything accepted must be a clean, relative, scheme-free local path,
// and the traversal, empty, and URL-scheme families must stay rejected.
func FuzzDisplayPath(f *testing.F) {
	for _, seed := range []string{
		"", ".html", "x.html", "a/b/c.html", "./x.html", "a//b.html",
		"a/./b.html", "../x.html", "a/../../x.html", "/etc/x.html",
		"file:///x.html", "http://x/y.html", "a\\b.html", "x\x00.html",
		"a.html.bak", "x.HTML", "é.html", "a/b.html/",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, path string) {
		if !validPath(path) {
			return
		}
		if !filepath.IsLocal(path) {
			t.Fatalf("validPath accepted non-local path %q", path)
		}
		if filepath.Clean(path) != path {
			t.Fatalf("validPath accepted unclean path %q", path)
		}
		if urlScheme.MatchString(path) || strings.ContainsAny(path, "\\\x00") {
			t.Fatalf("validPath accepted scheme or separator %q", path)
		}
	})
}
