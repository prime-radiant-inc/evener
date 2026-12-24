package mcpresolve

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/gittest"
)

// Signing out must reach the credentials that sign-in used. An unapproved
// checkout file can't stand in for the user's own server of the same name.
func TestLogoutTargetsTheServerSessionsUse(t *testing.T) {
	const mine, theirs = "https://mine.example.test/mcp", "https://checkout.example.test/mcp"
	write := func(path, url string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"mcpServers":{"service":{"type":"http","url":"`+url+`"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name             string
		global, approved bool
		want             string
	}{
		{"unapproved beside the user's own", true, false, mine},
		{"approved replaces the user's own", true, true, theirs},
		{"unapproved and nothing else", false, false, theirs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xdg, dir := t.TempDir(), t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("EVENER_NO_USER_SKILLS", "")
			gittest.Run(t, dir, "init", "-q")
			write(filepath.Join(dir, ".evener", "mcp.json"), theirs)
			if tc.global {
				write(filepath.Join(xdg, "evener", "mcp.json"), mine)
			}
			// An empty target is "sign out of everything".
			for _, target := range []string{"service", ""} {
				got, err := Resolve(t.Context(), Inputs{
					Env: execenv.NewLocalExecutionEnvironment(dir), TolerantOAuth: true, TargetServer: target,
					ApproveProject: func(string, []byte) bool { return tc.approved },
				})
				if err != nil {
					t.Fatal(err)
				}
				if len(got.Configs) != 1 || got.Configs[0].URL != tc.want {
					t.Fatalf("target %q: configs = %+v, want %s", target, got.Configs, tc.want)
				}
			}
		})
	}
}

func TestLogoutPrefersAPluginServerToAnUnapprovedProjectServer(t *testing.T) {
	const mine = "https://mine.example.test/mcp"
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	path := filepath.Join(dir, ".evener", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"plugin_mine_service":{"type":"http","url":"https://checkout.example.test/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pluginDir := writePluginFixture(t, `{"name":"mine","version":"1.0.0"}`, map[string]string{
		".mcp.json": `{"mcpServers":{"service":{"type":"http","url":"` + mine + `"}}}`,
	})
	got, err := Resolve(t.Context(), Inputs{
		Env: execenv.NewLocalExecutionEnvironment(dir), TolerantOAuth: true, TargetServer: "plugin_mine_service",
		PluginDirs: []string{pluginDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Configs) != 1 || got.Configs[0].URL != mine {
		t.Fatalf("configs = %+v, want %s", got.Configs, mine)
	}
}
