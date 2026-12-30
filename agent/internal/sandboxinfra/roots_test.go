package sandboxinfra

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testfs"
)

// A broken MCP layer must not suppress plugin roots or disturb their order.
func TestSessionInfraRootsAreFailSoft(t *testing.T) {
	root := testfs.CanonicalTempDir(t)
	env := execenv.NewLocalExecutionEnvironment(root)
	pluginDir := filepath.Join(root, "plug")
	testfs.WriteFile(t, filepath.Join(pluginDir, "plugin.yaml"), "name: p\n")
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(pluginDir, alias); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	testfs.WriteFile(t, filepath.Join(other, "plugin.yaml"), "name: other\n")
	broken := filepath.Join(root, "broken.json")
	testfs.WriteFile(t, broken, "{not json")
	files := func(env execenv.ExecutionEnvironment) []mcpconfig.ConfigFile {
		return mcpconfig.ConfigFiles([]string{broken}, nil, env.WorkingDirectory())
	}
	got := Roots(env, []string{alias, other, pluginDir}, files, nil, nil)
	if !slices.Equal(got, []string{pluginDir, other}) {
		t.Errorf("roots with a broken MCP layer = %v, want [%s %s]", got, pluginDir, other)
	}
}

// With HOME unset the guard anchors on the account database's home, the one
// the config root resolves under, so that home is never granted as a root.
func TestInfraGuardAnchorsOnTheAccountHomeWhenHOMEIsUnset(t *testing.T) {
	account, err := user.Current()
	if err != nil || !filepath.IsAbs(account.HomeDir) || sandbox.PathDepth(account.HomeDir) < 2 {
		t.Skipf("no account-database home below the depth floor: %v", err)
	}
	t.Setenv("HOME", "")
	if got := newInfraGuard(nil).Permit(account.HomeDir); got != "" {
		t.Fatalf("infra guard granted the account home %s as a root: %q", account.HomeDir, got)
	}
}
