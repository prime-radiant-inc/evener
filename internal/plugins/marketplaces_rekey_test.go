package plugins

import (
	"path/filepath"
	"testing"
)

// A rename moves exactly the entries keyed "@<oldName>", whatever else the
// key holds: a plugin's own '@' sits before that last one and parses back
// intact. An orphan a removed marketplace left under the target key loses to
// the entry moving onto it, and an install path follows the cache directory
// only when one moved.
func TestRekeyRegistry(t *testing.T) {
	oldCache, newCache := filepath.Join("cache", "acme"), filepath.Join("cache", "beta")
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", "acme"):    {{InstallPath: filepath.Join(oldCache, "widget", "abc")}},
		registryKey("wid@get", "acme"):   {{InstallPath: filepath.Join(oldCache, "wid@get", "abc")}},
		registryKey("other", "zeta"):     {{InstallPath: filepath.Join("cache", "zeta", "other", "def")}},
		registryKey("elsewhere", "acme"): {{InstallPath: filepath.Join("somewhere", "else")}},
		// An orphan a removed marketplace named beta left behind: removal drops
		// the registration but not the registry entries, so the rename target's
		// key is already taken and the live install has to win it.
		registryKey("widget", "beta"): {{InstallPath: filepath.Join(newCache, "widget", "ghost")}},
	}}
	got := rekeyRegistry(reg, registryKeyOwners(reg, Marketplaces{"acme": {}, "beta": {}, "zeta": {}}), "acme", "beta", oldCache, newCache)
	for _, plugin := range []string{"widget", "wid@get", "elsewhere"} {
		if _, still := got.Plugins[registryKey(plugin, "acme")]; still {
			t.Fatalf("old key %s survived", registryKey(plugin, "acme"))
		}
	}
	if p := got.Plugins[registryKey("widget", "beta")][0].InstallPath; p != filepath.Join(newCache, "widget", "abc") {
		t.Fatalf("InstallPath = %q, want the moved entry to beat the orphan already under that key", p)
	}
	if p := got.Plugins[registryKey("wid@get", "beta")][0].InstallPath; p != filepath.Join(newCache, "wid@get", "abc") {
		t.Fatalf("a plugin whose name carries '@' = %q, want it moved with its path", p)
	}
	if p := got.Plugins[registryKey("other", "zeta")][0].InstallPath; p != filepath.Join("cache", "zeta", "other", "def") {
		t.Fatalf("an unrelated entry changed: %q", p)
	}
	if p := got.Plugins[registryKey("elsewhere", "beta")][0].InstallPath; p != filepath.Join("somewhere", "else") {
		t.Fatalf("a path outside the cache changed: %q", p)
	}
	if got.Version != 2 {
		t.Fatalf("Version = %d", got.Version)
	}

	// With no cache directory moved, the keys move and every path stays.
	unmoved := rekeyRegistry(reg, registryKeyOwners(reg, Marketplaces{"acme": {}, "beta": {}, "zeta": {}}), "acme", "beta", "", "")
	if p := unmoved.Plugins[registryKey("widget", "beta")][0].InstallPath; p != filepath.Join(oldCache, "widget", "abc") {
		t.Fatalf("InstallPath = %q, want it left under the cache directory that did not move", p)
	}
}

// A key can end in more than one recorded name, and the longest is the
// marketplace it belongs to: migrating the shorter name has to leave the longer
// one's entries alone, or the longer marketplace's own migration later finds no
// keys matching it and its installs are silently reassigned.
func TestRekeyRegistry_ALongerRecordedNameKeepsItsKeys(t *testing.T) {
	mk := Marketplaces{"z": {}, "y@z": {}, "x@y@z": {}}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("plug", "z"):     {{InstallPath: "cache/z/plug/abc"}},
		registryKey("plug", "y@z"):   {{InstallPath: "cache/y@z/plug/abc"}},
		registryKey("wid@x", "y@z"):  {{InstallPath: "cache/y@z/wid@x/abc"}},
		registryKey("plug", "x@y@z"): {{InstallPath: "cache/x@y@z/plug/abc"}},
	}}

	got := rekeyRegistry(reg, registryKeyOwners(reg, mk), "z", "z-moved", "", "")
	for _, kept := range []string{
		registryKey("plug", "y@z"),
		registryKey("wid@x", "y@z"),
		registryKey("plug", "x@y@z"),
	} {
		if _, still := got.Plugins[kept]; !still {
			t.Fatalf("%s was taken by the migration of the shorter name; keys = %v", kept, got.Plugins)
		}
	}
	if _, moved := got.Plugins[registryKey("plug", "z-moved")]; !moved {
		t.Fatalf("keys = %v, want the shorter name's own key moved", got.Plugins)
	}
}

// Ownership is taken once for a pass, from the store as found. A rename writes
// a key under the name it took, and if ownership were recomputed against the
// names as they stand, a later rename whose name happens to match that key's
// suffix would claim it and assign its plugin and install path to the wrong
// marketplace.
func TestRekeyRegistry_KeepsOwnershipAcrossARenameInTheSamePass(t *testing.T) {
	mk := Marketplaces{"x@y": {}, "get@x-y": {}}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		"wid@get@x@y": {{InstallPath: "cache/x@y/wid@get/abc"}},
	}}
	owners := registryKeyOwners(reg, mk)

	// The first rename writes "wid@get@x-y", whose suffix "get@x-y" matches
	// another recorded name: this is the hazard the pass must not walk into.
	after := rekeyRegistry(reg, owners, "x@y", "x-y", "", "")
	if _, ok := after.Plugins["wid@get@x-y"]; !ok {
		t.Fatalf("keys = %v, want the key moved onto the name the rename took", after.Plugins)
	}
	if recomputed, _ := registryKeyOwner("wid@get@x-y", mk); recomputed != "get@x-y" {
		t.Fatalf("fixture no longer models the hazard: recomputing would name %q", recomputed)
	}

	// The second rename must leave it with the name it was keyed under.
	after = rekeyRegistry(after, owners, "get@x-y", "get-x-y", "", "")
	if _, stolen := after.Plugins["wid@get-x-y"]; stolen {
		t.Fatalf("keys = %v, want the key left with the name the first rename wrote", after.Plugins)
	}
	if _, kept := after.Plugins["wid@get@x-y"]; !kept {
		t.Fatalf("keys = %v, want the key kept under the name the first rename wrote", after.Plugins)
	}
}
