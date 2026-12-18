package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/rendezvous"
)

// A launch refused because the harness cannot resolve a program it needs
// carries that program and its install pointer as data, not only as a
// sentence the operator has to parse.
func TestHarnessLaunchMissingProgramReachesTheWire(t *testing.T) {
	dir := acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte("operator agent"), 0700); err != nil {
		t.Fatal(err)
	}
	connector := filepath.Join(root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(connector, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(connector, "pi-acp"), []byte("connector"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses-managed.toml"), []byte("enabled=['pi']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
		t.Fatal("refused launch reached the spawner")
		return rendezvous.Entry{}, nil
	}}

	host := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{Spawner: spawner}))
	defer host.Close()
	client := dialHubRPCInitialized(t, host)
	defer client.Close()
	_, err = appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{
		Harness: "pi", CWD: dir, Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
	})
	wire, _ := wireErrorData(t, err)
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("refusal code = %d: %v", wire.Code, err)
	}
	raw, err := json.Marshal(wire.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data struct{ Program, Install string }
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("refusal data %s: %v", raw, err)
	}
	if data.Program != "node" || !strings.Contains(data.Install, "nodejs.org") {
		t.Fatalf("missing fact = %+v from %s", data, raw)
	}
}
