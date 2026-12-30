package plugins

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

// bundledStoreEntries is what the bundled cache holds apart from the lock file
// publishers keep there. No assertion about published copies, set-aside slots
// or staging is about that file, and it exists in any store a publish or a
// preview has touched.
func bundledStoreEntries(t *testing.T, store string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(store)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(entries, func(e os.DirEntry) bool {
		return e.Name() == bundledLockName
	})
}

func writePlugin(t *testing.T, dir, name string, extra map[string]string) {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755)
	os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"),
		[]byte(`{"name":"`+name+`","version":"1.0.0"}`), 0o644)
	for rel, content := range extra {
		full := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(content), 0o644)
	}
}

func TestValidatePluginDir(t *testing.T) {
	good := filepath.Join(t.TempDir(), "good")
	writePlugin(t, good, "widget", nil)
	if err := validatePluginDir(good); err != nil {
		t.Fatalf("valid plugin rejected: %v", err)
	}
	if v := pluginManifestVersion(good); v != "1.0.0" {
		t.Fatalf("manifest version = %q, want 1.0.0", v)
	}

	// A broken agents/*.md (missing frontmatter name) must fail validation,
	// because agent/plugin.Load parses every component.
	bad := filepath.Join(t.TempDir(), "bad")
	writePlugin(t, bad, "widget", map[string]string{
		"agents/broken.md": "no frontmatter here",
	})
	if err := validatePluginDir(bad); err == nil {
		t.Fatal("broken plugin passed validation")
	}
}

// The manifest version is the first readable one, in the order Load tries the
// manifests: a manifest that cannot be parsed does not hide the version in the
// other, and a plugin with neither reports none.
func TestPluginManifestVersion_FallsThroughAnUnparseableManifest(t *testing.T) {
	dir := t.TempDir()
	if got := pluginManifestVersion(dir); got != "" {
		t.Fatalf("a plugin with no manifest reported version %q", got)
	}
	testfs.WriteFile(t, filepath.Join(dir, ".claude-plugin", "plugin.json"), "{")
	if got := pluginManifestVersion(dir); got != "" {
		t.Fatalf("an unparseable manifest alone reported version %q", got)
	}
	testfs.WriteFile(t, filepath.Join(dir, ".codex-plugin", "plugin.json"), `{"version":"v2"}`)
	if got := pluginManifestVersion(dir); got != "v2" {
		t.Fatalf("manifest version = %q, want the second manifest's v2", got)
	}
}
