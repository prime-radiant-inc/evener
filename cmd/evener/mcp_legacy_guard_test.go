package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/cmdutil"
)

type mcpLegacyTestEnv struct {
	configHome string
	stateHome  string
}

func newMCPLegacyTestEnv(t *testing.T, legacy string) mcpLegacyTestEnv {
	t.Helper()
	home := t.TempDir()
	env := mcpLegacyTestEnv{
		configHome: filepath.Join(home, ".config"),
		stateHome:  filepath.Join(home, ".local", "state"),
	}
	for _, dir := range []string{env.configHome, env.stateHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", env.configHome)
	t.Setenv("XDG_STATE_HOME", env.stateHome)
	t.Setenv("EVENER_STATE_DIR", "")
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
	legacyDir := filepath.Join(env.configHome, "serf")
	if legacy == "state" {
		legacyDir = filepath.Join(env.stateHome, "serf")
	}
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e mcpLegacyTestEnv) assertTargetsAbsent(t *testing.T) {
	t.Helper()
	for _, target := range []string{
		filepath.Join(e.configHome, "evener"),
		filepath.Join(e.stateHome, "evener"),
	} {
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("MCP command created %s (stat err=%v)", target, err)
		}
	}
}

func TestMCPCommandsCheckLegacyDataBeforeTouchingStoreOrPlugins(t *testing.T) {
	for _, legacy := range []string{"config", "state"} {
		t.Run("legacy "+legacy+" dir", func(t *testing.T) {
			commands := []struct {
				name string
				args func(workDir, configPath string) []string
			}{
				{
					name: "status",
					args: func(workDir, configPath string) []string {
						return []string{
							"status", "--dir", workDir, "--mcp-config", configPath,
							"--enabled-plugins=evener-feedback",
						}
					},
				},
				{
					name: "login",
					args: func(workDir, configPath string) []string {
						return []string{
							"login", "--dir", workDir, "--mcp-config", configPath,
							"--no-browser", "--enabled-plugins=evener-feedback", "alpha",
						}
					},
				},
				{
					name: "logout",
					args: func(workDir, configPath string) []string {
						return []string{
							"logout", "--all", "--dir", workDir, "--mcp-config", configPath,
							"--enabled-plugins=evener-feedback",
						}
					},
				},
			}
			for _, command := range commands {
				t.Run(command.name, func(t *testing.T) {
					env := newMCPLegacyTestEnv(t, legacy)
					workDir := t.TempDir()
					configPath := filepath.Join(t.TempDir(), "mcp.json")
					writeMCPConfigFile(t, configPath, map[string]map[string]any{
						"alpha": {"type": "http", "url": "http://127.0.0.1:1/mcp"},
					})
					var stdout, stderr bytes.Buffer
					err := runMCP(command.args(workDir, configPath), nil, &stdout, &stderr)
					if !errors.Is(err, cmdutil.ErrLegacySerfData) {
						t.Fatalf("mcp %s error = %v, want legacy Serf data diagnostic", command.name, err)
					}
					env.assertTargetsAbsent(t)
				})
			}
		})
	}
}

func TestMCPHelpBypassesLegacyDataGuard(t *testing.T) {
	for _, legacy := range []string{"config", "state"} {
		t.Run("legacy "+legacy+" dir", func(t *testing.T) {
			cases := []struct {
				name    string
				args    []string
				wantErr error
			}{
				{name: "no arguments"},
				{name: "help subcommand", args: []string{"help"}},
				{name: "-h flag", args: []string{"-h"}},
				{name: "--help flag", args: []string{"--help"}},
				{name: "status --help", args: []string{"status", "--help"}, wantErr: flag.ErrHelp},
				{name: "login --help", args: []string{"login", "--help"}, wantErr: flag.ErrHelp},
				{name: "logout --help", args: []string{"logout", "--help"}, wantErr: flag.ErrHelp},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					env := newMCPLegacyTestEnv(t, legacy)
					var stdout, stderr bytes.Buffer
					err := runMCP(tc.args, nil, &stdout, &stderr)
					switch {
					case tc.wantErr != nil:
						if !errors.Is(err, tc.wantErr) {
							t.Fatalf("runMCP(%v) error = %v, want %v", tc.args, err, tc.wantErr)
						}
					case err != nil:
						t.Fatalf("runMCP(%v) error = %v, want usage", tc.args, err)
					}
					if stdout.Len() != 0 || stderr.Len() == 0 {
						t.Fatalf("runMCP(%v) stdout = %q, stderr = %q; want usage on stderr only",
							tc.args, stdout.String(), stderr.String())
					}
					env.assertTargetsAbsent(t)
				})
			}
		})
	}
}
