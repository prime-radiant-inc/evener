package acpprofile

import (
	"os"
	"path/filepath"
	"testing"
)

// mcpIsolationRegistry is the healthy part of the registry: one absolute
// command manual profile. The Settings-managed row is the built-in "pi"
// recipe whose adapter lives in the private bin directory.
const mcpIsolationRegistry = "[[harness]]\nid='sibling'\ncommand='/bin/sh'\n"

// mcpIsolationRoot seeds a state root with a healthy manual sibling and an
// enabled managed "pi" row installed under <root>/harnesses/pi/bin.
func mcpIsolationRoot(t *testing.T) string {
	t.Helper()
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	installAdapter(t, filepath.Join(root, "harnesses", "pi", "bin"), "pi-acp")
	installAdapter(t, bin, "pi")
	installAdapter(t, bin, "node")
	if err := os.WriteFile(filepath.Join(root, managedFile), []byte("enabled=['pi']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeRegistry(t, root, mcpIsolationRegistry)
	return root
}

func inventoryByID(t *testing.T, root, id string) InventoryEntry {
	t.Helper()
	rows, err := Inventory(root)
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("inventory row %q missing", id)
	return InventoryEntry{}
}

// witnessMCPIsolationOverlay rewrites the registry as prefix + healthy rows +
// extra and asserts the healthy sibling and the managed row still load, with
// the managed row's private executable and launch gate unchanged.
func witnessMCPIsolationOverlay(t *testing.T, prefix, extra string) {
	t.Helper()
	root := mcpIsolationRoot(t)
	healthyManaged := inventoryByID(t, root, "pi")
	if !healthyManaged.ManagedConnector {
		t.Fatalf("baseline managed row lost its private executable: %+v", healthyManaged)
	}
	writeRegistry(t, root, prefix+mcpIsolationRegistry+extra)

	// Load is the boundary callers use; it must not fail as a whole.
	loaded, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed for the whole registry: %v", err)
	}
	present := map[string]bool{}
	for _, p := range loaded {
		present[p.ID] = true
	}
	wantLoaded := []string{"sibling"}
	if !healthyManaged.LaunchBlocked {
		wantLoaded = append(wantLoaded, "pi")
	}
	for _, id := range wantLoaded {
		if !present[id] {
			t.Fatalf("Load dropped healthy profile %q: %v", id, loaded)
		}
	}

	// Inventory exposes the managed row's private executable and launch gate.
	if got := inventoryByID(t, root, "sibling"); !got.Manual || !got.Installed {
		t.Fatalf("manual sibling not intact: %+v", got)
	}
	got := inventoryByID(t, root, "pi")
	if got.ManagedConnector != healthyManaged.ManagedConnector || got.LaunchBlocked != healthyManaged.LaunchBlocked || !got.Registered || !got.Installed {
		t.Fatalf("managed row changed by the overlay: got %+v want %+v", got, healthyManaged)
	}
}

func TestMCPOverlayMalformedBlockIsolatesProfile(t *testing.T) {
	witnessMCPIsolationOverlay(t, "", "\n[mcp.sibling]\ntools='yes'\n")
}

func TestMCPOverlayMalformedTopLevelMCPValueIsolatesFile(t *testing.T) {
	witnessMCPIsolationOverlay(t, "mcp = 'oops'\n", "")
}

func TestMCPOverlayUnknownNestedKeyIsolatesProfile(t *testing.T) {
	witnessMCPIsolationOverlay(t, "", "\n[mcp.sibling]\ntools=true\nextra=1\n")
}

func TestMCPOverlayModeFullAndTraditional(t *testing.T) {
	root := mcpIsolationRoot(t)
	writeRegistry(t, root, mcpIsolationRegistry+`
[mcp.sibling]
mode = "full"

[mcp.pi]
mode = "full"
children = ["pi"]
`)
	sibling, err := Lookup(root, "sibling")
	if err != nil {
		t.Fatalf("Lookup sibling: %v", err)
	}
	if !sibling.FullToolsMode() || !sibling.MCPToolsEnabled() {
		t.Fatalf("sibling full mode flags wrong: full=%v tools=%v", sibling.FullToolsMode(), sibling.MCPToolsEnabled())
	}

	pi, err := Lookup(root, "pi")
	if err != nil {
		t.Fatalf("Lookup pi: %v", err)
	}
	if !pi.FullToolsMode() || !pi.MCPToolsEnabled() {
		t.Fatalf("managed pi full mode flags wrong: full=%v tools=%v", pi.FullToolsMode(), pi.MCPToolsEnabled())
	}
	if got := inventoryByID(t, root, "pi"); !got.ManagedConnector {
		t.Fatalf("managed pi lost its private connector under mode overlay: %+v", got)
	}
}

func TestMCPOverlayMalformedModeIsolatesKeyOnly(t *testing.T) {
	root := mcpIsolationRoot(t)
	writeRegistry(t, root, mcpIsolationRegistry+`
[mcp.sibling]
tools = true
mode = "bogus"
`)
	sibling, err := Lookup(root, "sibling")
	if err != nil {
		t.Fatalf("Lookup sibling: %v", err)
	}
	if sibling.FullToolsMode() {
		t.Fatalf("malformed mode must fall back to traditional, got full=%v", sibling.FullToolsMode())
	}
	if !sibling.MCPToolsEnabled() {
		t.Fatalf("malformed mode must not drop valid tools=true key")
	}
}
