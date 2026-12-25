package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/launchconfig"
)

func TestLoadConfig_Hosts(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		wantErr error
		check   func(*testing.T, Config)
	}{
		{
			name: "absent hosts table yields zero hosts",
			toml: `addr = "127.0.0.1:9180"`,
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 0 {
					t.Fatalf("Hosts = %+v, want none", cfg.Hosts)
				}
			},
		},
		{
			name: "one valid host decodes every field",
			toml: "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\nuser = \"jesse\"\nevener_path = \"/usr/local/bin/evener\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"127.0.0.1:9280\"\nroots = [\"/Users/jesse/src\"]\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 1 {
					t.Fatalf("Hosts = %+v, want 1", cfg.Hosts)
				}
				got := cfg.Hosts[0]
				if got.Name != "m4" || got.SSH != "m4.local" || got.User != "jesse" ||
					got.EvenerPath != "/usr/local/bin/evener" ||
					got.ConfigPath != "/etc/evener/hub.toml" || got.Addr != "127.0.0.1:9280" ||
					len(got.Roots) != 1 || got.Roots[0] != "/Users/jesse/src" {
					t.Fatalf("host mismatch: %+v", got)
				}
			},
		},
		{
			// Validation trims, so the values LoadConfig hands out must be the
			// trimmed ones: otherwise a padded ssh passes validation and then
			// reaches consumers in a form they cannot resolve.
			//
			// This asserts EVERY field on purpose. validateHostConfigs maps
			// HostConfig to hostreg.Host and copies the normalized values back by
			// hand, so a field added to one side but not the other would silently
			// pass validation while reaching consumers un-normalized — the bug
			// this function exists to prevent. A new field belongs in this fixture.
			name: "padded values come back normalized",
			toml: "[[hosts]]\nname = \"  m4  \"\nssh = \"  m4.local  \"\nuser = \"  jesse  \"\nevener_path = \"  /usr/local/bin/evener  \"\nconfig_path = \"  /etc/evener/hub.toml  \"\naddr = \"  127.0.0.1:9280  \"\nroots = [\"  /Users/jesse/src  \"]\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 1 {
					t.Fatalf("Hosts = %+v, want 1", cfg.Hosts)
				}
				got := cfg.Hosts[0]
				if got.Name != "m4" || got.SSH != "m4.local" || got.User != "jesse" ||
					got.EvenerPath != "/usr/local/bin/evener" ||
					got.ConfigPath != "/etc/evener/hub.toml" || got.Addr != "127.0.0.1:9280" ||
					len(got.Roots) != 1 || got.Roots[0] != "/Users/jesse/src" {
					t.Fatalf("LoadConfig returned an unnormalized host: %+v", got)
				}
			},
		},
		{
			name:    "duplicate names",
			toml:    "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\n\n[[hosts]]\nname = \"m4\"\nssh = \"m4b.local\"\n",
			wantErr: hostreg.ErrDuplicateHost,
		},
		{
			name:    "reserved local",
			toml:    "[[hosts]]\nname = \"local\"\nssh = \"h\"\n",
			wantErr: hostreg.ErrReservedName,
		},
		{
			name:    "dotdot alone",
			toml:    "[[hosts]]\nname = \"..\"\nssh = \"h\"\n",
			wantErr: hostreg.ErrInvalidName,
		},
		{
			name:    "dotdot inside",
			toml:    "[[hosts]]\nname = \"a..b\"\nssh = \"h\"\n",
			wantErr: hostreg.ErrInvalidName,
		},
		{
			name:    "slash in name",
			toml:    "[[hosts]]\nname = \"a/b\"\nssh = \"h\"\n",
			wantErr: hostreg.ErrInvalidName,
		},
		{
			name:    "space in name",
			toml:    "[[hosts]]\nname = \"a b\"\nssh = \"h\"\n",
			wantErr: hostreg.ErrInvalidName,
		},
		{
			name:    "colon in name",
			toml:    "[[hosts]]\nname = \"a:b\"\nssh = \"h\"\n",
			wantErr: hostreg.ErrInvalidName,
		},
		{
			name:    "empty ssh",
			toml:    "[[hosts]]\nname = \"m4\"\nssh = \"  \"\n",
			wantErr: hostreg.ErrMissingSSH,
		},
		{
			name:    "user with ssh already carrying a user",
			toml:    "[[hosts]]\nname = \"m4\"\nssh = \"u@h\"\nuser = \"jesse\"\n",
			wantErr: hostreg.ErrAmbiguousSSHUser,
		},
		{
			name:    "empty root",
			toml:    "[[hosts]]\nname = \"m4\"\nssh = \"h\"\nroots = [\"ok\", \" \"]\n",
			wantErr: hostreg.ErrEmptyRoot,
		},
		{
			name: "config_path without addr",
			toml: "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\nconfig_path = \"/etc/evener/hub.toml\"\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 1 || cfg.Hosts[0].ConfigPath != "/etc/evener/hub.toml" || cfg.Hosts[0].Addr != "" {
					t.Fatalf("config-only host=%+v", cfg.Hosts)
				}
			},
		},
		{
			name: "addr without config_path",
			toml: "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\naddr = \"127.0.0.1:9180\"\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 1 || cfg.Hosts[0].Addr != "127.0.0.1:9180" || cfg.Hosts[0].ConfigPath != "" {
					t.Fatalf("bootstrap-only host=%+v", cfg.Hosts)
				}
			},
		},
		{
			name: "specific-interface bootstrap addr",
			toml: "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"10.0.0.5:9180\"\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 1 || cfg.Hosts[0].Addr != "10.0.0.5:9180" {
					t.Fatalf("specific-interface listener=%+v", cfg.Hosts)
				}
			},
		},
		{
			name: "DNS bootstrap addr",
			toml: "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"hub.example:9180\"\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 1 || cfg.Hosts[0].Addr != "hub.example:9180" {
					t.Fatalf("DNS listener=%+v", cfg.Hosts)
				}
			},
		},
		{
			name:    "addr without a port",
			toml:    "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"127.0.0.1\"\n",
			wantErr: ErrHostAddr,
		},
		{
			name:    "addr with an out-of-range port",
			toml:    "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"127.0.0.1:70000\"\n",
			wantErr: ErrHostAddr,
		},
		{
			// Listener spellings remain unchanged in config. They are not remote
			// probe targets or attachment destinations.
			name: "loopback and wildcard addrs load",
			toml: "[[hosts]]\nname = \"a\"\nssh = \"a.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"127.0.0.1:9180\"\n\n" +
				"[[hosts]]\nname = \"b\"\nssh = \"b.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"127.0.0.2:9180\"\n\n" +
				"[[hosts]]\nname = \"c\"\nssh = \"c.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"[::1]:9180\"\n\n" +
				"[[hosts]]\nname = \"d\"\nssh = \"d.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"localhost:9180\"\n\n" +
				"[[hosts]]\nname = \"e\"\nssh = \"e.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"0.0.0.0:9180\"\n\n" +
				"[[hosts]]\nname = \"f\"\nssh = \"f.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \"[::]:9180\"\n\n" +
				"[[hosts]]\nname = \"g\"\nssh = \"g.local\"\nconfig_path = \"/etc/evener/hub.toml\"\naddr = \":9180\"\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 7 {
					t.Fatalf("Hosts = %+v, want 7", cfg.Hosts)
				}
				for i, want := range []string{"127.0.0.1:9180", "127.0.0.2:9180", "[::1]:9180", "localhost:9180", "0.0.0.0:9180", "[::]:9180", ":9180"} {
					if cfg.Hosts[i].Addr != want {
						t.Fatalf("host %d addr = %q, want %q", i, cfg.Hosts[i].Addr, want)
					}
				}
			},
		},
		{
			name: "multiple hosts preserve order",
			toml: "[[hosts]]\nname = \"m4\"\nssh = \"m4.local\"\n\n[[hosts]]\nname = \"studio\"\nssh = \"studio.local\"\n",
			check: func(t *testing.T, cfg Config) {
				if len(cfg.Hosts) != 2 {
					t.Fatalf("Hosts = %+v, want 2", cfg.Hosts)
				}
				if cfg.Hosts[0].Name != "m4" || cfg.Hosts[1].Name != "studio" {
					t.Fatalf("host order: %+v", cfg.Hosts)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.toml")
			if err := os.WriteFile(path, []byte(tt.toml), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LoadConfig error = %v, want errors.Is %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			tt.check(t, cfg)
		})
	}
}

func TestLoadConfig_MissingFileHasZeroHosts(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "absent.toml"))
	if err != nil {
		t.Fatalf("LoadConfig missing: %v", err)
	}
	if len(cfg.Hosts) != 0 {
		t.Fatalf("Hosts = %+v, want none for a missing hub.toml", cfg.Hosts)
	}
}

func TestLoadConfig_DefaultsWhenMissing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	// TestMain (testmain_test.go) already points XDG_STATE_HOME at its own
	// throwaway root; clear it here so HubStateRoot exercises the HOME
	// fallback this test asserts on.
	t.Setenv("XDG_STATE_HOME", "")
	cfg, err := LoadConfig(filepath.Join(dir, "nope.toml"))
	if err != nil {
		t.Fatalf("LoadConfig missing: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9180" {
		t.Errorf("Addr default: got %q", cfg.Addr)
	}
	if cfg.SpawnTimeout != 30*time.Second {
		t.Errorf("SpawnTimeout default: got %v", cfg.SpawnTimeout)
	}
	if cfg.PastResultsPerPage != 50 {
		t.Errorf("PastResultsPerPage default: got %d", cfg.PastResultsPerPage)
	}
	wantHubStateRoot := filepath.Join(dir, "home", ".local", "state", "evener")
	if cfg.HubStateRoot != wantHubStateRoot {
		t.Errorf("HubStateRoot default: got %q, want %q", cfg.HubStateRoot, wantHubStateRoot)
	}
	if !cfg.PluginAutoUpgrade {
		t.Error("PluginAutoUpgrade default: got false, want true (per-plugin autoUpgrade opt-in is the real gate)")
	}
	if cfg.PluginAutoUpgradeInterval != 12*time.Hour {
		t.Errorf("PluginAutoUpgradeInterval default: got %v, want 12h", cfg.PluginAutoUpgradeInterval)
	}
	if cfg.ResumeKilledSessionsOnBoot {
		t.Error("ResumeKilledSessionsOnBoot default: got true, want false (boot auto-resume is opt-in)")
	}
}

func TestLoadConfig_PluginAutoUpgradeExplicitFalseSticks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(path, []byte(`plugin_auto_upgrade = false`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.PluginAutoUpgrade {
		t.Error("explicit plugin_auto_upgrade = false was overridden back to true")
	}
	// interval default still applies even though auto-upgrade is off.
	if cfg.PluginAutoUpgradeInterval != 12*time.Hour {
		t.Errorf("PluginAutoUpgradeInterval: got %v, want 12h", cfg.PluginAutoUpgradeInterval)
	}
}

func TestLoadConfig_ResumeKilledSessionsOnBootExplicitTrueSticks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(path, []byte(`resume_killed_sessions_on_boot = true`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.ResumeKilledSessionsOnBoot {
		t.Error("explicit resume_killed_sessions_on_boot = true was dropped")
	}
}

func TestLoadConfig_PluginAutoUpgradeIntervalOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(path, []byte(`plugin_auto_upgrade_interval = "1h"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.PluginAutoUpgradeInterval != time.Hour {
		t.Errorf("PluginAutoUpgradeInterval: got %v, want 1h", cfg.PluginAutoUpgradeInterval)
	}
	if !cfg.PluginAutoUpgrade {
		t.Error("PluginAutoUpgrade should still default true when only the interval is overridden")
	}
}

// TestLoadConfig_PluginAutoUpgradeIntervalGuardsAgainstBadValues covers
// values time.NewTicker would panic or busy-loop on. BurntSushi/toml v1.6.0
// parses a negative duration string ("-1h") and a bare integer ("12", read
// as a nanosecond count) without error, so neither trips a naive `== 0`
// guard: time.NewTicker(-1h) panics (d <= 0), and time.NewTicker(12ns) spins
// the daemon in a busy loop. Both must be caught by applyConfigDefaults.
func TestLoadConfig_PluginAutoUpgradeIntervalGuardsAgainstBadValues(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want time.Duration
	}{
		{"zero falls back to default", `plugin_auto_upgrade_interval = "0s"`, 12 * time.Hour},
		{"negative falls back to default", `plugin_auto_upgrade_interval = "-1h"`, 12 * time.Hour},
		{"bare integer (units confusion) clamped to floor", `plugin_auto_upgrade_interval = 12`, time.Minute},
		{"positive but sub-minute clamped to floor", `plugin_auto_upgrade_interval = "30s"`, time.Minute},
		{"exactly the floor is left alone", `plugin_auto_upgrade_interval = "1m"`, time.Minute},
		{"a normal value is left alone", `plugin_auto_upgrade_interval = "2h"`, 2 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hub.toml")
			if err := os.WriteFile(path, []byte(tt.toml), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if cfg.PluginAutoUpgradeInterval != tt.want {
				t.Errorf("PluginAutoUpgradeInterval = %v, want %v", cfg.PluginAutoUpgradeInterval, tt.want)
			}
		})
	}
}

func TestLoadConfig_DefaultsHubStateRootWhenOmitted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("XDG_STATE_HOME", "")
	path := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(path, []byte(`addr = "127.0.0.1:9191"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := filepath.Join(dir, "home", ".local", "state", "evener")
	if cfg.HubStateRoot != want {
		t.Fatalf("HubStateRoot = %q, want %q", cfg.HubStateRoot, want)
	}
}

func TestLoadConfig_PreservesExplicitHubStateRoot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	explicit := filepath.Join(dir, "explicit-state")
	if err := os.WriteFile(path, []byte(`hub_state_root = "`+explicit+`"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HubStateRoot != explicit {
		t.Fatalf("HubStateRoot = %q, want %q", cfg.HubStateRoot, explicit)
	}
}

func TestPublicURLConfig(t *testing.T) {
	tests := []struct {
		name string
		url  string
		ok   bool
	}{
		{name: "empty is allowed", url: "", ok: true},
		{name: "http origin", url: "http://192.168.1.20:9180", ok: true},
		{name: "https origin with root slash", url: "https://hub.example.test/", ok: true},
		{name: "rejects userinfo", url: "https://user@hub.example.test", ok: false},
		{name: "rejects path", url: "https://hub.example.test/hub", ok: false},
		{name: "rejects query", url: "https://hub.example.test?token=no", ok: false},
		{name: "rejects fragment", url: "https://hub.example.test#section", ok: false},
		{name: "rejects other schemes", url: "ftp://hub.example.test", ok: false},
		{name: "rejects port above 65535", url: "http://192.168.1.20:99999", ok: false},
		{name: "rejects port zero", url: "http://192.168.1.20:0", ok: false},
		{name: "rejects explicit empty port", url: "http://host:", ok: false},
		{name: "accepts omitted port", url: "http://host", ok: true},
		{name: "accepts minimum valid port", url: "http://host:1", ok: true},
		{name: "accepts maximum valid port", url: "http://host:65535", ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.toml")
			if err := os.WriteFile(path, []byte(`public_url = "`+tt.url+`"`), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tt.ok {
				if err != nil {
					t.Fatalf("LoadConfig: %v", err)
				}
				if cfg.PublicURL != tt.url {
					t.Fatalf("PublicURL = %q, want %q", cfg.PublicURL, tt.url)
				}
				return
			}
			if err == nil {
				t.Fatalf("LoadConfig accepted invalid public_url %q", tt.url)
			}
		})
	}
}

func TestLoadConfig_ParsesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	body := `
addr = "127.0.0.1:9180"
past_index_db = "/tmp/evener-index.db"
spawn_timeout = "10s"
past_results_per_page = 25
future_option = "ignored"
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.SpawnTimeout != 10*time.Second {
		t.Errorf("SpawnTimeout: got %v", cfg.SpawnTimeout)
	}
	if cfg.PastResultsPerPage != 25 {
		t.Errorf("PastResultsPerPage: got %d", cfg.PastResultsPerPage)
	}
	if cfg.PastIndexDB != "/tmp/evener-index.db" {
		t.Errorf("PastIndexDB: got %q", cfg.PastIndexDB)
	}
}

// TestLoadConfig_MachineRoots pins hub.toml's top-level `roots` — the hub's own
// machine's project roots, reported in ServerInfo: entries are trimmed, blank
// ones dropped, and an absent key leaves no roots.
func TestLoadConfig_MachineRoots(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	body := `
roots = ["  /Users/jesse/git  ", "", "   ", "/srv/work"]
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if want := []string{"/Users/jesse/git", "/srv/work"}; !slices.Equal(cfg.Roots, want) {
		t.Fatalf("Roots = %v, want %v", cfg.Roots, want)
	}

	absent, err := LoadConfig(filepath.Join(t.TempDir(), "hub.toml"))
	if err != nil {
		t.Fatalf("LoadConfig (missing): %v", err)
	}
	if absent.Roots != nil {
		t.Fatalf("Roots = %v, want nil for an absent key", absent.Roots)
	}
}

func TestLoadConfig_RejectsRemovedCodexSections(t *testing.T) {
	tests := []struct {
		name    string
		section string
		body    string
	}{
		{name: "sources empty value", section: "codex_sources", body: "codex_sources = []"},
		{name: "sources table", section: "codex_sources", body: "[codex_sources]\nendpoint = \"wss://secret.example/session\""},
		{name: "sources array of tables", section: "codex_sources", body: "[[codex_sources]]\nendpoint = \"wss://secret.example/session\"\nbearer_token = \"secret-value\""},
		{name: "launches empty value", section: "codex_launches", body: "codex_launches = []"},
		{name: "launches table", section: "codex_launches", body: "[codex_launches]\nbinary = \"/secret/codex\""},
		{name: "launches array of tables", section: "codex_launches", body: "[[codex_launches]]\nbinary = \"/secret/codex\"\n[codex_launches.env]\nTOKEN = \"secret-value\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.toml")
			if err := os.WriteFile(path, []byte(tt.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(path)
			if err == nil {
				t.Fatalf("LoadConfig accepted removed %s configuration", tt.section)
			}
			message := err.Error()
			for _, want := range []string{tt.section, "Codex agent integration has been removed", "remove it from hub.toml"} {
				if !strings.Contains(message, want) {
					t.Errorf("error %q does not contain %q", message, want)
				}
			}
			for _, secret := range []string{"secret.example", "secret-value", "/secret/codex"} {
				if strings.Contains(message, secret) {
					t.Errorf("error exposed configured value %q: %q", secret, message)
				}
			}
		})
	}
}

func TestDefaultConfigPath_RespectsHome(t *testing.T) {
	t.Setenv("HOME", "/tmp/fakehome")
	t.Setenv("XDG_CONFIG_HOME", "")
	got := DefaultConfigPath()
	want := "/tmp/fakehome/.config/evener/hub.toml"
	if got != want {
		t.Fatalf("DefaultConfigPath: got %q, want %q", got, want)
	}
}

func TestDefaultStateGlob_RespectsXDGStateHome(t *testing.T) {
	t.Setenv("HOME", "/tmp/fakehome")
	t.Setenv("XDG_STATE_HOME", "/srv/evener-state")
	got, err := DefaultStateGlob()
	want := "/srv/evener-state/evener/projects/*"
	if err != nil || got != want {
		t.Fatalf("DefaultStateGlob: got %q, %v, want %q", got, err, want)
	}
}

func TestDefaultPastIndexDBPath_RespectsHome(t *testing.T) {
	t.Setenv("HOME", "/tmp/fakehome")
	t.Setenv("XDG_STATE_HOME", "")
	got, err := DefaultPastIndexDBPath()
	want := "/tmp/fakehome/.local/state/evener/index.db"
	if err != nil || got != want {
		t.Fatalf("DefaultPastIndexDBPath: got %q, %v, want %q", got, err, want)
	}
}

// TestDaemonIdleConfigOmittedAndZero pins the tri-state at the heart of the
// one-hour Hub default: an omitted key inherits the DefaultConfig value of
// one hour, while an explicit "0s" is a legitimate operator choice (automatic
// retirement disabled) and must NOT be floored back to the default by
// applyConfigDefaults. Unlike plugin_auto_upgrade_interval, zero here is not
// a panic risk — it is the documented kill switch.
func TestDaemonIdleConfigOmittedAndZero(t *testing.T) {
	t.Run("omitted inherits the one-hour default", func(t *testing.T) {
		dir := t.TempDir()
		cfg, err := LoadConfig(filepath.Join(dir, "nope.toml"))
		if err != nil {
			t.Fatalf("LoadConfig missing: %v", err)
		}
		if cfg.DaemonIdleTimeout != time.Hour {
			t.Errorf("DaemonIdleTimeout omitted: got %v, want 1h", cfg.DaemonIdleTimeout)
		}
	})
	t.Run("file without the key inherits the one-hour default", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "hub.toml")
		if err := os.WriteFile(path, []byte(`addr = "127.0.0.1:9999"`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.DaemonIdleTimeout != time.Hour {
			t.Errorf("DaemonIdleTimeout unset in file: got %v, want 1h", cfg.DaemonIdleTimeout)
		}
	})
	t.Run("explicit zero disables automatic retirement", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "hub.toml")
		if err := os.WriteFile(path, []byte(`daemon_idle_timeout = "0s"`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.DaemonIdleTimeout != 0 {
			t.Errorf("DaemonIdleTimeout explicit zero: got %v, want 0 (disabled)", cfg.DaemonIdleTimeout)
		}
	})
	t.Run("explicit value is honored", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "hub.toml")
		if err := os.WriteFile(path, []byte(`daemon_idle_timeout = "5m"`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.DaemonIdleTimeout != 5*time.Minute {
			t.Errorf("DaemonIdleTimeout: got %v, want 5m", cfg.DaemonIdleTimeout)
		}
	})
}

// TestDaemonIdleConfigRejectsNegative covers the value the controller
// constructor (agent.NewRetirementController) would refuse at launch: a
// negative duration must fail config load with a named error rather than
// crashing every spawned daemon at startup.
func TestDaemonIdleConfigRejectsNegative(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(path, []byte(`daemon_idle_timeout = "-5m"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("LoadConfig accepted a negative daemon_idle_timeout")
	}
}

// TestDaemonIdleConfigRejectsMalformed covers a duration string
// time.ParseDuration cannot read; the TOML decode itself must surface it.
func TestDaemonIdleConfigRejectsMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(path, []byte(`daemon_idle_timeout = "soon"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("LoadConfig accepted a malformed daemon_idle_timeout")
	}
}

// TestDaemonIdleConfigRejectsInteger covers a bare integer, which
// BurntSushi/toml decodes as a nanosecond count without error: `= 3600`
// (plausible shorthand for one hour) would silently arm a 3.6µs idle deadline
// and churn retire/resume on every spawned daemon. The field's contract is a
// duration string, so reject the integer form with a message that names it —
// and deliberately do NOT floor it, since "0s" is the documented kill switch
// (see TestDaemonIdleConfigOmittedAndZero).
func TestDaemonIdleConfigRejectsInteger(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		got  string
	}{
		{name: "positive integer shorthand for one hour", body: `daemon_idle_timeout = 3600`, got: "3600"},
		{name: "bare zero", body: `daemon_idle_timeout = 0`, got: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hub.toml")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(path)
			if err == nil {
				t.Fatalf("LoadConfig accepted the integer form %q", tc.body)
			}
			if !errors.Is(err, errIntegerDuration) {
				t.Fatalf("error must name the duration-string form, got: %v", err)
			}
			if !strings.Contains(err.Error(), tc.got) {
				t.Fatalf("error must name the offending integer %s, got: %v", tc.got, err)
			}
		})
	}
}

// TestHubSpawnResumePassDaemonIdleTimeout proves the Hub's configured value
// actually reaches the daemon's argv on BOTH launch paths — the historical
// reconstruction resume performs must not silently drop it. The fake evener
// records its serve argv; both Spawn and Resume must carry the same
// --daemon-idle-timeout pair rendered from the Hub config.
func TestHubSpawnResumePassDaemonIdleTimeout(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	argsOut := filepath.Join(dir, "serve-args.txt")
	t.Setenv("SERVE_ARGS_OUT", argsOut)
	bin := filepath.Join(dir, "fake-evener")
	script := `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  printf '{"protocol":"evener-appwire-v7","launch_flags":["api-log","peer-messaging"]}\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  printf '%s\n' "$@" >> "$SERVE_ARGS_OUT"
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`
	writeFakeEvener(t, bin, script)

	cfg := DefaultConfig()
	cfg.SpawnTimeout = 2 * time.Second
	cfg.DaemonIdleTimeout = 7 * time.Minute
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir}

	if _, err := spawner.Spawn(context.Background(), hubcore.SpawnRequest{
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/test"}},
		WorkingDir: dir,
		Provider:   "ollama",
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if _, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:  "01JRESUME",
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/test"}},
		WorkingDir: dir,
		Provider:   "ollama",
	}); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	data, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("read serve args: %v", err)
	}
	// The fake records one arg per line; each "serve" line starts a launch.
	var launches [][]string
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "serve" {
			launches = append(launches, nil)
			continue
		}
		if len(launches) == 0 {
			t.Fatalf("serve args captured before any serve invocation: %q", data)
		}
		launches[len(launches)-1] = append(launches[len(launches)-1], line)
	}
	if len(launches) != 2 {
		t.Fatalf("serve argv captured %d times, want 2 (spawn + resume): %q", len(launches), data)
	}
	for i, args := range launches {
		if got := argValue(args, "--daemon-idle-timeout"); got != (7 * time.Minute).String() {
			t.Errorf("launch %d --daemon-idle-timeout = %q, want %q (argv %v)", i, got, (7 * time.Minute).String(), args)
		}
		if !slices.Contains(args, "--peer-messaging") {
			t.Errorf("launch %d omits --peer-messaging with the hub switch on (argv %v)", i, args)
		}
	}
}

// TestPeerMessagingConfig pins the hub-wide switch: absent means on, and an
// explicit false survives loading.
func TestPeerMessagingConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{name: "absent", body: "", want: true},
		{name: "on", body: "peer_messaging = true\n", want: true},
		{name: "off", body: "peer_messaging = false\n", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.toml")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.PeerMessaging != tc.want {
				t.Fatalf("PeerMessaging = %v, want %v", cfg.PeerMessaging, tc.want)
			}
		})
	}
}

// TestHubTOMLRefusesUnknownFieldsInReservedRecordTables pins roborev round 6's
// second finding: the reserved [host_records] and [generations] tables are
// decoded into typed structs and reconstructed on every rewrite, so a field this
// build does not decode would be silently dropped by the next write. Spec 08 §6
// is explicit that forward preservation is not offered for a reserved record
// this build does not recognize: "a reserved value whose shape this build cannot
// decode is refused loudly before any rewrite". Unknown keys outside the
// reserved set stay the operator's data and still load.
func TestHubTOMLRefusesUnknownFieldsInReservedRecordTables(t *testing.T) {
	const host = "[[hosts]]\nname = \"alpha\"\nssh = \"alpha.example\"\n"
	refusals := map[string]string{
		"unknown field in a live record": host +
			"\n[host_records.alpha]\nincarnation_id = \"inc-alpha\"\npresence_epoch = 1\nnewer_field = \"from a newer build\"\n",
		"unknown field in a high-water mark": host +
			"\n[generations.alpha]\ngeneration = 1\nincarnation_id = \"inc-alpha\"\npresence_epoch = 1\nnewer_field = 2\n",
		"unknown subtable inside a mark": host +
			"\n[generations.alpha]\ngeneration = 1\nincarnation_id = \"inc-alpha\"\npresence_epoch = 1\n\n[generations.alpha.extra]\nfield = true\n",
	}
	for name, doc := range refusals {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.toml")
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(path); err != nil {
				t.Fatalf("the operator's config refused over a record section: %v", err)
			}
			_, err := readLegacyRecords(path)
			if err == nil {
				t.Fatal("a reserved record carrying a field this build does not decode loaded, want a refusal")
			}
			if !strings.Contains(err.Error(), "newer_field") && !strings.Contains(err.Error(), "extra") {
				t.Fatalf("the refusal does not name the unknown field: %v", err)
			}
		})
	}
	// Unknown keys outside the reserved set are operator data, not refusals.
	path := filepath.Join(t.TempDir(), "hub.toml")
	doc := host + "\n[operator_notes]\nnote = \"mine\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Fatalf("an unknown key outside the reserved set refused: %v", err)
	}
}

// TestLoadConfig_HostProbeAndFreeSpaceKnobs pins the two owner-adjustable
// deploy-pipeline knobs (deploy pipeline 08b §6 step 2's probe timeout, §10's
// minimum-free-space floor): the documented defaults ship when the file does
// not mention them, explicit values stick, and a non-positive value floors back
// to the default rather than disarming the check.
func TestLoadConfig_HostProbeAndFreeSpaceKnobs(t *testing.T) {
	t.Run("defaults when omitted", func(t *testing.T) {
		cfg, err := LoadConfig(filepath.Join(t.TempDir(), "nope.toml"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.HostProbeTimeout != DefaultHostProbeTimeout {
			t.Errorf("HostProbeTimeout default: got %v, want %v", cfg.HostProbeTimeout, DefaultHostProbeTimeout)
		}
		if cfg.HostMinFreeSpaceBytes != DefaultHostMinFreeSpaceBytes {
			t.Errorf("HostMinFreeSpaceBytes default: got %d, want %d", cfg.HostMinFreeSpaceBytes, DefaultHostMinFreeSpaceBytes)
		}
	})

	t.Run("explicit values stick", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hub.toml")
		doc := "host_probe_timeout = \"30s\"\nhost_min_free_space_bytes = 1048576\n"
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.HostProbeTimeout != 30*time.Second {
			t.Errorf("HostProbeTimeout = %v, want 30s", cfg.HostProbeTimeout)
		}
		if cfg.HostMinFreeSpaceBytes != 1048576 {
			t.Errorf("HostMinFreeSpaceBytes = %d, want 1048576", cfg.HostMinFreeSpaceBytes)
		}
	})

	t.Run("non-positive values floor back to the defaults", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hub.toml")
		doc := "host_probe_timeout = \"0s\"\nhost_min_free_space_bytes = 0\n"
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.HostProbeTimeout != DefaultHostProbeTimeout {
			t.Errorf("HostProbeTimeout = %v, want the default %v", cfg.HostProbeTimeout, DefaultHostProbeTimeout)
		}
		if cfg.HostMinFreeSpaceBytes != DefaultHostMinFreeSpaceBytes {
			t.Errorf("HostMinFreeSpaceBytes = %d, want the default %d", cfg.HostMinFreeSpaceBytes, DefaultHostMinFreeSpaceBytes)
		}
	})

	t.Run("a bare integer probe timeout is refused, never read as nanoseconds", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hub.toml")
		if err := os.WriteFile(path, []byte("host_probe_timeout = 10\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(path)
		if err == nil {
			t.Fatal("a bare integer host_probe_timeout loaded, want the duration-string refusal")
		}
		if !errors.Is(err, errIntegerDuration) || !strings.Contains(err.Error(), "host_probe_timeout") {
			t.Fatalf("refusal %q does not name the duration-string rule for host_probe_timeout", err)
		}
	})
}

// With no XDG_STATE_HOME and no home directory the hub has nowhere to keep
// state: loading the config reports it instead of defaulting to a relative
// directory, and the next load with a home recovers.
func TestLoadConfigReportsNoStateHome(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "hub.toml")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home

	if _, err := LoadConfig(missing); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("LoadConfig error = %v, want ErrNoStateHome", err)
	}
	if _, err := DefaultStateGlob(); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("DefaultStateGlob error = %v, want ErrNoStateHome", err)
	}
	if _, err := DefaultPastIndexDBPath(); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("DefaultPastIndexDBPath error = %v, want ErrNoStateHome", err)
	}

	// An operator-chosen hub_state_root needs no home.
	chosen := filepath.Join(t.TempDir(), "state")
	explicit := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(explicit, []byte("hub_state_root = "+strconv.Quote(chosen)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(explicit)
	if err != nil || cfg.HubStateRoot != chosen {
		t.Fatalf("LoadConfig with hub_state_root = %q, %v, want %q", cfg.HubStateRoot, err, chosen)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err = LoadConfig(missing)
	if want := filepath.Join(home, ".local", "state", "evener"); err != nil || cfg.HubStateRoot != want {
		t.Fatalf("LoadConfig after the home returned = %q, %v, want %q", cfg.HubStateRoot, err, want)
	}
}

// TestDaemonNiceConfig pins the daemon_nice knob: an absent key leaves the
// daemon at the hub's own priority, every value an unprivileged hub can apply
// (0..19) loads, and a value outside that range is refused at load rather than
// reaching Setpriority on every spawn.
func TestDaemonNiceConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		body    string // empty writes no config file: the absent-key case
		want    int
		refused bool
	}{
		{name: "absent file leaves the default", want: 0},
		{name: "zero", body: "daemon_nice = 0\n", want: 0},
		{name: "ten", body: "daemon_nice = 10\n", want: 10},
		{name: "nineteen", body: "daemon_nice = 19\n", want: 19},
		{name: "negative", body: "daemon_nice = -1\n", refused: true},
		{name: "above the range", body: "daemon_nice = 20\n", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "hub.toml")
			if tc.body != "" {
				if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := LoadConfig(path)
			if tc.refused {
				if err == nil {
					t.Fatalf("LoadConfig accepted %q", tc.body)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadConfig(%q): %v", tc.body, err)
			}
			if cfg.DaemonNice != tc.want {
				t.Fatalf("DaemonNice = %d, want %d", cfg.DaemonNice, tc.want)
			}
		})
	}
}

// TestDaemonNiceSurvivesHubTOMLRewrite proves a host mutation keeps the
// operator's daemon_nice value: the writer rewrites only its machine-managed
// tables, so the knob must decode back after a rewrite.
func TestDaemonNiceSurvivesHubTOMLRewrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, []byte("daemon_nice = 12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeHubTOMLHosts(path, []hostreg.Host{{Name: "alpha", SSH: "alpha.example"}}); err != nil {
		t.Fatalf("rewrite hub.toml: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig after rewrite: %v", err)
	}
	if cfg.DaemonNice != 12 {
		t.Fatalf("DaemonNice after rewrite = %d, want 12", cfg.DaemonNice)
	}
}

// TestHarnessLaunchCarriesPeerMessaging pins the arguments a harness session's
// process receives. Harness launches skip the ordinary launch layers but still
// follow the hub switch.
func TestHarnessLaunchCarriesPeerMessaging(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, launch := range []string{"spawn", "resume"} {
			t.Run(fmt.Sprintf("%s switch=%t", launch, on), func(t *testing.T) {
				r, _ := envCaptureRuntime(t, singleFixtureHarness(t))
				r.spawner.Cfg.PeerMessaging = on
				argsOut := filepath.Join(t.TempDir(), "args.out")
				writeFakeEvener(t, r.spawner.EvenerBinary, fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
mkdir -p "$EVENER_RUN_DIR"
echo '{"pid":'$$',"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}' > "$EVENER_RUN_DIR/$$.json"
sleep 1
`, argsOut))
				var err error
				if launch == "spawn" {
					_, err = r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{ACPHarness: "fixture", WorkingDir: t.TempDir(), StateDir: t.TempDir()})
				} else {
					_, err = r.spawner.Resume(t.Context(), hubcore.ResumeRequest{SessionID: "s", ACPHarness: "fixture", WorkingDir: t.TempDir(), StateDir: t.TempDir()})
				}
				if err != nil {
					t.Fatal(err)
				}
				args, err := os.ReadFile(argsOut)
				if err != nil {
					t.Fatal(err)
				}
				if got := slices.Contains(strings.Split(string(args), "\n"), "--peer-messaging"); got != on {
					t.Fatalf("--peer-messaging = %v, want %v (argv %q)", got, on, args)
				}
			})
		}
	}
}

func TestLoadConfig_MalformedTOMLIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(path)
	if _, ok := errors.AsType[toml.ParseError](err); !ok {
		t.Fatalf("LoadConfig(malformed TOML) error = %v, want a TOML parse error", err)
	}
}

func TestLoadConfig_EmptyFileGetsTheDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(empty file): %v", err)
	}
	if cfg.Addr != DefaultConfig().Addr || cfg.PluginAutoUpgradeInterval != DefaultConfig().PluginAutoUpgradeInterval {
		t.Fatalf("empty file config = %+v, want the defaults", cfg)
	}
}

func TestApplyConfigDefaultsFillsUnsetFieldsAndKeepsSetOnes(t *testing.T) {
	var cfg Config
	applyConfigDefaults(&cfg)
	if cfg.PastIndexRebuild != 60*time.Second || cfg.SpawnTimeout != 30*time.Second || cfg.PastResultsPerPage != 50 ||
		cfg.NavigationCacheBytes != defaultNavigationCacheBytes || cfg.HostProbeTimeout != DefaultHostProbeTimeout {
		t.Fatalf("defaults for an empty config = %+v", cfg)
	}

	set := Config{PastIndexRebuild: time.Hour, SpawnTimeout: time.Hour, PastResultsPerPage: 7, NavigationCacheBytes: 1, HostProbeTimeout: time.Hour}
	applyConfigDefaults(&set)
	if set.PastIndexRebuild != time.Hour || set.SpawnTimeout != time.Hour || set.PastResultsPerPage != 7 ||
		set.NavigationCacheBytes != 1 || set.HostProbeTimeout != time.Hour {
		t.Fatalf("configured values were replaced: %+v", set)
	}
}
