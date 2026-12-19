package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/rendezvous"
)

// wireDiagnosticData is the part of a refusal's data a client reads.
type wireDiagnosticData struct {
	appwire.ErrorData
	Program        string                     `json:"program"`
	Diagnostic     *appwire.HarnessDiagnostic `json:"diagnostic"`
	DiagnosticText string                     `json:"diagnosticText"` //nolint:tagliatelle // the appwire error data's camelCase key
}

func decodeWireDiagnosticData(t *testing.T, err error) wireDiagnosticData {
	t.Helper()
	wire, _ := wireErrorData(t, err)
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var data wireDiagnosticData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("refusal data %s: %v", raw, err)
	}
	return data
}

func TestWithWireDiagnosticKeepsErrorDataAndMissingFact(t *testing.T) {
	d := acpdiag.Diagnostic{ID: "pi", Class: acpdiag.ClassExited, Stderr: diagnosticMarker}
	roundTrip := func(w appwire.WireError) wireDiagnosticData {
		raw, err := json.Marshal(w.Data)
		if err != nil {
			t.Fatal(err)
		}
		var data wireDiagnosticData
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		return data
	}

	missing := appwire.HarnessUnavailable("msg", "node", "https://nodejs.org/").NotAccepted("m1")
	got := roundTrip(withWireDiagnostic(missing, d, true))
	if got.Program != "node" || got.MutationOutcome != appwire.MutationOutcomeNotAccepted || got.ClientMutationID != "m1" {
		t.Fatalf("kept fields = %+v", got)
	}
	if got.Diagnostic == nil || got.Diagnostic.Class != string(acpdiag.ClassExited) || got.DiagnosticText == "" {
		t.Fatalf("diagnostic = %+v", got)
	}

	unknown := appwire.MutationUnknown("m2", "msg")
	got = roundTrip(withWireDiagnostic(unknown, d, true))
	if got.RetryDisposition != appwire.RetryDispositionBlocked || got.Diagnostic == nil {
		t.Fatalf("uncertain = %+v", got)
	}

	if out := withWireDiagnostic(missing, d, false); !equalWire(t, out, missing) {
		t.Fatalf("not ok changed the wire: %+v", out)
	}
}

func equalWire(t *testing.T, a, b appwire.WireError) bool {
	t.Helper()
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return bytes.Equal(ra, rb)
}

func TestLaunchDiagnosticErrorKeepsTheChain(t *testing.T) {
	d := acpdiag.Diagnostic{ID: "pi", Class: acpdiag.ClassHarnessError}
	base := wrapPreExecSpawnError(errors.New("boom"))
	err := withLaunchDiagnostic(base, d, true)
	if got, ok := launchDiagnosticOf(err); !ok || got.ID != "pi" {
		t.Fatalf("launchDiagnosticOf = %+v, %t", got, ok)
	}
	if !spawnRefusedBeforeCreation(err, "") {
		t.Fatal("the pre-exec marker was lost behind the diagnostic")
	}
	if err.Error() != base.Error() {
		t.Fatalf("message changed: %q", err.Error())
	}
	if same := withLaunchDiagnostic(base, d, false); !errors.Is(same, base) {
		t.Fatal("not ok must return the error unchanged")
	}
}

// startRPCWithSpawnError starts a managed pi launch whose spawner fails with
// spawnErr and returns the thread/start error.
func startRPCWithSpawnError(t *testing.T, mutationID string, spawnErr error) error {
	t.Helper()
	root, _ := managedPi(t)
	if err := acpprofile.Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{}, spawnErr
	}}
	host := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{Spawner: spawner, HubStateRoot: t.TempDir(), LaunchConfigRoot: t.TempDir()}))
	defer host.Close()
	client := dialHubRPCInitialized(t, host)
	defer client.Close()
	_, err := appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{
		ClientMutationID: mutationID, Harness: "pi", CWD: t.TempDir(),
		Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
	})
	return err
}

func markedLaunchError(t *testing.T, base error) error {
	t.Helper()
	return withLaunchDiagnostic(base, acpdiag.Diagnostic{ID: "pi", Class: acpdiag.ClassHarnessError, Stderr: diagnosticMarker}, true)
}

func TestThreadStartRefusedCarriesDiagnostic(t *testing.T) {
	err := startRPCWithSpawnError(t, "m-refused", markedLaunchError(t, wrapPreExecSpawnError(errors.New("refused"))))
	data := decodeWireDiagnosticData(t, err)
	if data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.Diagnostic == nil || data.Diagnostic.Class != string(acpdiag.ClassHarnessError) {
		t.Fatalf("refused data = %+v", data)
	}
	if wire, _ := wireErrorData(t, err); strings.Contains(wire.Message, diagnosticMarker) || !strings.Contains(data.DiagnosticText, diagnosticMarker) {
		t.Fatalf("harness output must reach only diagnosticText: message %q, data %+v", wire.Message, data)
	}
}

func TestThreadStartUncertainCarriesDiagnostic(t *testing.T) {
	err := startRPCWithSpawnError(t, "m-uncertain", markedLaunchError(t, errors.New("no answer")))
	data := decodeWireDiagnosticData(t, err)
	if data.MutationOutcome != appwire.MutationOutcomeUnknown || data.RetryDisposition != appwire.RetryDispositionBlocked || data.Diagnostic == nil {
		t.Fatalf("uncertain data = %+v", data)
	}
}

func TestThreadStartUnkeyedCarriesDiagnostic(t *testing.T) {
	err := startRPCWithSpawnError(t, "", markedLaunchError(t, errors.New("failed")))
	data := decodeWireDiagnosticData(t, err)
	if data.Diagnostic == nil || data.DiagnosticText == "" {
		t.Fatalf("unkeyed data = %+v", data)
	}
}

func TestThreadStartLookupRefusalCarriesDiagnostic(t *testing.T) {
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
	data := decodeWireDiagnosticData(t, err)
	if data.Program != "node" || data.Diagnostic == nil || data.Diagnostic.Class != string(acpdiag.ClassProgramMissing) {
		t.Fatalf("lookup refusal data = %+v", data)
	}
	if _, found, loadErr := acpdiag.Load(root, "pi"); loadErr != nil || found {
		t.Fatalf("a hub-side refusal recorded history: found=%t err=%v", found, loadErr)
	}
}

func TestThreadStartRegistryUnreadableCarriesDiagnostic(t *testing.T) {
	dir := acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness\n"), 0600); err != nil {
		t.Fatal(err)
	}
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
	data := decodeWireDiagnosticData(t, err)
	if data.Diagnostic == nil || data.Diagnostic.Class != string(acpdiag.ClassRegistryUnreadable) {
		t.Fatalf("registry refusal data = %+v", data)
	}
}
