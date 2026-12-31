package hub

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
)

func TestHubDisplayName(t *testing.T) {
	long := strings.Repeat("é", 200)
	for _, tc := range []struct {
		name, setting, hostname, want string
	}{
		{"the setting beats the hostname", "Attic", "studio.local", "Attic"},
		{"a blank setting falls back to the hostname", " \t ", "studio.local", "studio"},
		{"only a trailing .local is dropped", "", "studio.local.lan", "studio.local.lan"},
		{"control characters are dropped from the setting", " At\x1b\ntic\x00 ", "studio", "Attic"},
		{"control characters are dropped from the hostname", "", "stu\x07dio.local\n", "studio"},
		{"a setting of only control characters falls back", "\x01\x02", "studio", "studio"},
		{"neither gives a name", "", "", ""},
	} {
		if got := hubDisplayName(tc.setting, tc.hostname); got != tc.want {
			t.Errorf("%s: hubDisplayName(%q, %q) = %q, want %q", tc.name, tc.setting, tc.hostname, got, tc.want)
		}
	}
	got := hubDisplayName(long, "studio")
	if utf8.RuneCountInString(got) != appwire.HubNameRunes || !strings.HasPrefix(long, got) {
		t.Errorf("a long name was not cut to %d runes: %d", appwire.HubNameRunes, utf8.RuneCountInString(got))
	}
}

// TestHubInitializeSendsTheNameInHubToml pins the path from the config key to
// the handshake of the web server the hub starts.
func TestHubInitializeSendsTheNameInHubToml(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "hub.toml")
	if err := os.WriteFile(path, []byte("hub_name = \"Attic\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	r := newStoreRuntime(filepath.Join(root, "index.db"))
	r.cfg.HubName = cfg.HubName
	closeStores, err := r.openStores()
	if err != nil {
		t.Fatalf("openStores: %v", err)
	}
	t.Cleanup(closeStores)
	web, closeWeb := r.buildWeb(nil, "test-host")
	t.Cleanup(closeWeb)

	message := web.appRPC.NewConnection("test").HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	if message.Response == nil {
		t.Fatalf("initialize response = %#v, want success", message)
	}
	response, ok := message.Response.Result.(appwire.InitializeResponse)
	if !ok {
		t.Fatalf("initialize result = %T, want appwire.InitializeResponse", message.Response.Result)
	}
	if got := response.ServerInfo.HubName; got != "Attic" {
		t.Errorf("ServerInfo.HubName = %q, want the hub.toml hub_name", got)
	}
}

// The name the hub identifies with on its hosts' bridges is the name it
// reports to clients in initialize: hub.toml's hub_name, else the machine's
// hostname, resolved once for both.
func TestRunMainNamesTheHubAlikeToHostsAndClients(t *testing.T) {
	prior := hubHostname
	hubHostname = func() (string, error) { return "studio.local", nil }
	defer func() { hubHostname = prior }()
	for _, tc := range []struct {
		name, setting, want string
	}{
		{"the setting names the hub", "Attic", "Attic"},
		{"the hostname names the hub", "", "studio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cfg, deps := newTraceMainTestDeps(t)
			loadConfig := deps.loadConfig
			deps.loadConfig = func(path string, create bool) (Config, error) {
				loaded, err := loadConfig(path, create)
				loaded.HubName = tc.setting
				return loaded, err
			}
			var got sshconn.Options
			deps.newSSHManager = func(reg *hostreg.Registry, opts sshconn.Options) *sshconn.Manager {
				got = opts
				return sshconn.New(reg, opts)
			}
			var reported string
			deps.afterWeb = func(web *WebServer) {
				message := web.appRPC.NewConnection("test").HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
				response, ok := message.Response.Result.(appwire.InitializeResponse)
				if !ok {
					t.Fatalf("initialize result = %#v, want appwire.InitializeResponse", message.Response)
				}
				reported = response.ServerInfo.HubName
			}
			var stderr bytes.Buffer
			if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
				t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
			}
			if got.SessionToolsHubName != tc.want || reported != tc.want {
				t.Fatalf("the hosts' bridges identify as %q and initialize reports %q, want %q for both", got.SessionToolsHubName, reported, tc.want)
			}
		})
	}
}
