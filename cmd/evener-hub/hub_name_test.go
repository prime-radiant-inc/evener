package hub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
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
	if utf8.RuneCountInString(got) != hubNameRunes || !strings.HasPrefix(long, got) {
		t.Errorf("a long name was not cut to %d runes: %d", hubNameRunes, utf8.RuneCountInString(got))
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
