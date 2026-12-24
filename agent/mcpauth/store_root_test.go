package mcpauth_test

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/launchconfig"
)

func TestDefaultStoreRootAbsoluteAndLaunchconfigCarried(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
	if _, err := mcpauth.DefaultStoreRoot(); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("DefaultStoreRoot without state home error = %v, want ErrNoStateHome", err)
	}

	workDir := t.TempDir()
	t.Chdir(workDir)
	relativeStateHome := filepath.Join("relative", "state")
	t.Setenv("XDG_STATE_HOME", relativeStateHome)
	root, err := mcpauth.DefaultStoreRoot()
	if err != nil {
		t.Fatalf("DefaultStoreRoot: %v", err)
	}
	want := filepath.Join(workDir, relativeStateHome, "evener", "mcp-oauth")
	if !filepath.IsAbs(root) || root != want {
		t.Fatalf("DefaultStoreRoot = %q, want absolute %q", root, want)
	}

	env := launchconfig.ToEnv(launchconfig.EnvInputs{
		Resolved:          launchconfig.Resolved{Effective: launchconfig.Layer{Env: map[string]string{"XDG_STATE_HOME": relativeStateHome}}},
		HubStateRoot:      "/hub/state",
		MCPOAuthStoreRoot: root,
	})
	entry := "EVENER_MCP_OAUTH_STORE_ROOT=" + root
	if !slices.Contains(env, entry) {
		t.Fatalf("launchconfig environment missing %q: %v", entry, env)
	}
}
