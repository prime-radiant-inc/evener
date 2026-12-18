package acpprofile

import "testing"

// TestMCPChildrenKeepsToolsOptIn pins the [mcp.<id>] block's symmetric fail
// isolation: whatever happens to a children allowlist, a well-formed tools
// opt-in in the same block stays in force. A malformed children list fails
// only itself.
func TestMCPChildrenKeepsToolsOptIn(t *testing.T) {
	for _, tc := range []struct{ name, block string }{
		{"well-formed", "[mcp.codex]\ntools=true\nchildren=['opencode','claude']\n"},
		{"malformed", "[mcp.codex]\ntools=true\nchildren=[123]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, bin := t.TempDir(), t.TempDir()
			t.Setenv("PATH", bin)
			installAdapter(t, bin, "codex-acp")
			installAdapter(t, bin, "codex")
			writeRegistry(t, root, "[[harness]]\nid='codex'\n"+tc.block)

			profiles, err := Load(root)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			for _, profile := range profiles {
				if profile.ID != "codex" {
					continue
				}
				if !profile.MCPToolsEnabled() {
					t.Fatalf("codex MCPToolsEnabled() = false, want true for block %q", tc.block)
				}
				return
			}
			t.Fatalf("codex profile missing from Load result: %v", profiles)
		})
	}
}
