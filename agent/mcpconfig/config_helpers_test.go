package mcpconfig

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// writeGlobalMCPConfigAt writes the user-global mcp.json under configRoot
// (the userdirs layout: <configRoot>/evener/mcp.json) with one server.
func writeGlobalMCPConfigAt(t *testing.T, configRoot, name, command string) {
	t.Helper()
	body := fmt.Sprintf(`{"mcpServers": {%q: {"command": %q}}}`, name, command)
	writeMCPFixture(t, filepath.Join(configRoot, "evener", "mcp.json"), body)
}

// projectLayerRepo builds a real one-commit repository whose committed
// .evener/mcp.json is body, and returns the checkout's canonical root.
//
// A real repository is what this half of the authorization needs: the identity
// the check compares is resolved by execenv from the ".git" layout, so a fake
// environment with a scripted git answer has no identity to compare.
func projectLayerRepo(t *testing.T, body string) string {
	t.Helper()
	base := t.TempDir()
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "main")
	writeMCPFixture(t, filepath.Join(main, ".evener", "mcp.json"), body)
	gittest.Run(t, main, "add", ".evener/mcp.json")
	gittest.Run(t, main, "commit", "-q", "-m", "project mcp config")
	return main
}

// linkedWorktreeOf adds a linked worktree of main on a new branch, so the
// checkout holds exactly the committed bytes at a different absolute path.
func linkedWorktreeOf(t *testing.T, main string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, main, "worktree", "add", "-q", wt, "-b", "feat")
	return wt
}

// serverConfigByName indexes configs by server name for the assertions below.
func serverConfigByName(configs []ServerConfig) map[string]ServerConfig {
	byName := make(map[string]ServerConfig, len(configs))
	for _, c := range configs {
		byName[c.Name] = c
	}
	return byName
}

// mustServerMap decodes the mcpServers map out of one config body, for building a
// startup record's per-server digests the way discovery does.
func mustServerMap(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var cf mcpConfigFile
	if err := json.Unmarshal(body, &cf); err != nil {
		t.Fatalf("decode fixture config: %v", err)
	}
	return cf.MCPServers
}

// symlinkedWorkspace returns a workspace path whose spelling differs from its
// canonical one.
//
// That is the shape every t.TempDir() has on Darwin, where /var is a symlink to
// /private/var: Git-root discovery canonicalizes the root, so a fixture that
// builds a startup record out of the RAW t.TempDir spelling records a path the
// authorization check never resolves, and every server in the layer is then
// unauthorizable. Building the symlink explicitly reproduces the shape on every
// platform instead of only on the ones that happen to have it.
func symlinkedWorkspace(t *testing.T) string {
	t.Helper()
	realRoot := t.TempDir()
	root := filepath.Join(t.TempDir(), "linked-root")
	if err := os.Symlink(realRoot, root); err != nil {
		t.Fatal(err)
	}
	return root
}

// warnedAbout reports whether any warning names the given server.
func warnedAbout(warnings []string, server string) bool {
	for _, w := range warnings {
		if strings.Contains(w, server) {
			return true
		}
	}
	return false
}

// approveAll is a user who approved every project config.
func approveAll(string, []byte) bool { return true }
