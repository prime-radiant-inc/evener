package plugins

import (
	"os"
	"path/filepath"
	"testing"
)

// The Board's notices pulse skips re-deriving the plugin world while
// RegistryStamp holds still, so the stamp's contract is load-bearing:
// every operation that changes what List reads must move it. A fresh
// store's unwritten registry is the zero stamp, and install, disable,
// enable, setAutoUpgrade, and uninstall each rewrite the registry file,
// so each must produce a different identity. An uninstall of a
// directory-source plugin leaves the source directory intact — the
// registry move is what clears a cached notice naming it.
func TestRegistryStampMovesWithEveryRegistryWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir-acme")
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "plugins", "widget")
	writePlugin(t, source, "widget", nil)

	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})

	fresh := m.RegistryStamp()
	if fresh.Exists {
		t.Fatalf("a fresh store's stamp = %+v, want the zero stamp (registry not yet written)", fresh)
	}

	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	installed := m.RegistryStamp()
	if installed == fresh {
		t.Fatalf("install left the registry stamp at %+v, want a new identity", installed)
	}

	if err := m.SetEnabled(ctx, "widget", "acme", false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	disabled := m.RegistryStamp()
	if disabled == installed {
		t.Fatalf("disable left the registry stamp at %+v, want a new identity", disabled)
	}

	if err := m.SetEnabled(ctx, "widget", "acme", true); err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}
	enabled := m.RegistryStamp()
	if enabled == disabled {
		t.Fatalf("enable left the registry stamp at %+v, want a new identity", enabled)
	}

	if err := m.SetAutoUpgrade(ctx, "widget", "acme", true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}
	auto := m.RegistryStamp()
	if auto == enabled {
		t.Fatalf("setAutoUpgrade left the registry stamp at %+v, want a new identity", auto)
	}

	if err := m.Remove(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	removed := m.RegistryStamp()
	if removed == auto {
		t.Fatalf("uninstall left the registry stamp at %+v, want a new identity", removed)
	}
	if _, err := os.Stat(filepath.Join(source, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("directory-source uninstall removed the source tree: %v", err)
	}
}
