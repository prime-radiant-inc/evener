package acpprofile

import (
	"slices"
	"testing"
)

// loadMCPBlockProfile loads the "codex" profile from a registry carrying block
// as its [mcp.codex] table.
func loadMCPBlockProfile(t *testing.T, block string) Profile {
	t.Helper()
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	installAdapter(t, bin, "codex-acp")
	installAdapter(t, bin, "codex")
	writeRegistry(t, root, "[[harness]]\nid='codex'\n"+block)
	profiles, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, profile := range profiles {
		if profile.ID == "codex" {
			return profile
		}
	}
	t.Fatalf("codex profile missing from Load result: %v", profiles)
	return Profile{}
}

// TestMCPChildrenFailIsolation pins that a children allowlist and a tools
// opt-in in one block fail independently: a malformed key leaves the other in
// force, a non-string element fails the whole children key, a block with
// children alone opts tools out, and a well-formed children list keeps a tools
// opt-in in force.
func TestMCPChildrenFailIsolation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		block    string
		tools    bool
		children []string
	}{
		{"malformed children keeps tools", "[mcp.codex]\ntools=true\nchildren=[123]\n", true, nil},
		{"malformed tools keeps children", "[mcp.codex]\ntools='yes'\nchildren=['opencode']\n", false, []string{"opencode"}},
		{"non-string element fails whole children key", "[mcp.codex]\ntools=true\nchildren=['opencode',123]\n", true, nil},
		{"children only leaves tools opted out", "[mcp.codex]\nchildren=['opencode','claude']\n", false, []string{"opencode", "claude"}},
		{"well-formed children keeps tools", "[mcp.codex]\ntools=true\nchildren=['opencode','claude']\n", true, []string{"opencode", "claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := loadMCPBlockProfile(t, tc.block)
			if got := profile.MCPChildren(); !slices.Equal(got, tc.children) {
				t.Fatalf("MCPChildren() = %v, want %v for block %q", got, tc.children, tc.block)
			}
			if got := profile.MCPToolsEnabled(); got != tc.tools {
				t.Fatalf("MCPToolsEnabled() = %v, want %v for block %q", got, tc.tools, tc.block)
			}
		})
	}
}
