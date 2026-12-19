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
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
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

// missingProgramError is the typed refusal a harness launcher produces when the
// operator's host lacks a program the installation needs.
func missingProgramError(program, install string) error {
	return &acpprofile.MissingError{ID: "pi", Missing: acpprofile.MissingFact{Program: program, Install: install}}
}

// assertMissingProgramData reads the refusal's typed missing fact.
func assertMissingProgramData(t *testing.T, wire appwire.WireError) {
	t.Helper()
	raw, err := json.Marshal(wire.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data struct{ Program, Install string }
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("refusal data %s: %v", raw, err)
	}
	if data.Program != "node" || data.Install == "" {
		t.Fatalf("missing fact = %+v from %s", data, raw)
	}
}

// A spawn that refuses before starting its child carries the typed missing fact
// through the launch refusal, not just a sentence naming the program.
func TestHarnessSpawnMissingProgramReachesTheWire(t *testing.T) {
	dir := t.TempDir()
	root, _ := managedPi(t)
	if err := acpprofile.Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{}, missingProgramError("node", "https://nodejs.org/")
	}}
	host := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{Spawner: spawner, LaunchConfigRoot: t.TempDir()}))
	defer host.Close()
	client := dialHubRPCInitialized(t, host)
	defer client.Close()
	_, err := appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{
		Harness: "pi", CWD: dir, Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
	})
	wire, _ := wireErrorData(t, err)
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("refusal code = %d: %v", wire.Code, err)
	}
	assertMissingProgramData(t, wire)
}

// A resume that refuses carries the same typed fact.
func TestResumeMissingProgramReachesTheWire(t *testing.T) {
	acpTestHost(t)
	cfg, sessionID, _ := savedACPThread(t)
	cfg.Roster = hubcore.NewRoster(cfg.RunDir, failedRPCProber{})
	cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{}, missingProgramError("node", "https://nodejs.org/")
	}}
	_, err := hubThreadResume(t.Context(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Session: sessionID})
	wire, _ := wireErrorData(t, err)
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("refusal code = %d: %v", wire.Code, err)
	}
	assertMissingProgramData(t, wire)
}

// Asking a harness for its config options reports the typed missing fact too, so
// the browser can point at the program instead of a generic failure.
func TestHarnessOptionsMissingProgramReachesTheWire(t *testing.T) {
	root, _ := managedPi(t)
	if err := acpprofile.Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(os.Getenv("PATH"), "node")); err != nil {
		t.Fatal(err)
	}
	_, err := hubHarnessOptions(t.Context(), hubcore.WebConfig{}, appwire.HarnessOptionsParams{Harness: "pi"})
	wire, _ := wireErrorData(t, err)
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("refusal code = %d: %v", wire.Code, err)
	}
	assertMissingProgramData(t, wire)
}

// A resume that refuses with a diagnostic keeps the typed missing fact and adds
// the diagnostic beside it.
func TestResumeMissingProgramCarriesDiagnostic(t *testing.T) {
	acpTestHost(t)
	cfg, sessionID, _ := savedACPThread(t)
	cfg.Roster = hubcore.NewRoster(cfg.RunDir, failedRPCProber{})
	d := acpdiag.Diagnostic{ID: "fixture", Class: acpdiag.ClassProgramMissing, Stderr: diagnosticMarker}
	cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{}, acplaunch.WithDiagnostic(missingProgramError("node", "https://nodejs.org/"), d, true)
	}}
	_, err := hubThreadResume(t.Context(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Session: sessionID})
	data := decodeWireDiagnosticData(t, err)
	if data.Program != "node" || data.Diagnostic == nil || data.Diagnostic.Class != string(d.Class) || !strings.Contains(data.DiagnosticText, diagnosticMarker) {
		t.Fatalf("resume refusal data = %+v", data)
	}
}
