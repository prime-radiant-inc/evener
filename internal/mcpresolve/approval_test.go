package mcpresolve

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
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

// A file in the project that its launch settings name follows the same rule, and a
// broken one is a warning rather than the end of the list.
func TestProjectNamedFileFollowsProjectApproval(t *testing.T) {
	const mine, theirs = "https://mine.example.test/mcp", "https://checkout.example.test/mcp"
	xdg, dir := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	named := filepath.Join(dir, "tools.json")
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server := func(url string) string { return `{"mcpServers":{"service":{"type":"http","url":"` + url + `"}}}` }
	write(filepath.Join(xdg, "evener", "mcp.json"), server(mine))
	write(named, server(theirs))
	resolve := func(approved, logout bool, target string) (Result, error) {
		return Resolve(t.Context(), Inputs{
			Env: execenv.NewLocalExecutionEnvironment(dir), TolerantOAuth: logout, TargetServer: target,
			MCPConfigFiles: mcpconfig.ConfigFiles([]string{named}, []string{named}, dir),
			ApproveProject: func(project string, _ []byte) bool { return approved && project == dir },
		})
	}
	for _, approved := range []bool{false, true} {
		want := mine
		if approved {
			want = theirs
		}
		for _, use := range []struct {
			logout bool
			target string
		}{{false, ""}, {true, ""}, {true, "service"}} {
			got, err := resolve(approved, use.logout, use.target)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Configs) != 1 || got.Configs[0].URL != want {
				t.Fatalf("approved=%v %+v: configs = %+v, want %s", approved, use, got.Configs, want)
			}
		}
	}

	// With no server of the user's own, stored credentials stay removable.
	if err := os.Remove(filepath.Join(xdg, "evener", "mcp.json")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", "service"} {
		got, err := resolve(false, true, target)
		if err != nil || len(got.Configs) != 1 || got.Configs[0].URL != theirs {
			t.Fatalf("logout %q from an unapproved file: %+v, %v", target, got.Configs, err)
		}
	}

	write(named, "{")
	if got, err := resolve(true, false, ""); err != nil || len(got.Warnings) != 1 {
		t.Fatalf("broken file: %+v, %v, want one warning", got, err)
	}
	if _, err := resolve(true, true, "service"); err == nil {
		t.Fatal("a sign-out went on past a file that could declare its server")
	}
	if err := os.Remove(named); err != nil {
		t.Fatal(err)
	}
	if got, err := resolve(true, false, ""); err != nil || len(got.Warnings) != 1 {
		t.Fatalf("missing file: %+v, %v, want one warning", got, err)
	}
}
