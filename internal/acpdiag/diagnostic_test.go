package acpdiag

import (
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/internal/acpprofile"
)

func TestSummaryHasNoDetail(t *testing.T) {
	d := Diagnostic{
		Class: ClassHarnessError, Step: "session_new", PATH: "/bin", Account: "me", NextStep: "step", Error: "err",
		DeclaredEnv: []EnvName{{Name: "KEY", Set: true}}, Peer: &PeerError{Message: "m"}, Stderr: "e",
	}
	s := d.Summary()
	if s.Stderr != "" || s.PATH != "" || s.Account != "" || s.Peer != nil || s.DeclaredEnv != nil || s.Error != "" {
		t.Fatalf("Summary kept detail: %+v", s)
	}
	if s.Class != d.Class || s.Step != d.Step || s.NextStep != d.NextStep {
		t.Fatalf("Summary dropped summary fields: %+v", s)
	}
	if d.Stderr == "" {
		t.Fatal("Summary mutated its receiver")
	}
}

// A Diagnostic with every field set must keep each Summary-tier field and drop
// each Detail-tier field. The non-zero guard makes a field added to Diagnostic
// fail here until it is assigned a tier.
func TestSummaryKeepsExactlyTheSummaryTier(t *testing.T) {
	d := Diagnostic{
		ID: "pi", Time: time.Unix(1700000000, 0).UTC(), Launcher: LauncherCheck, WorkingDir: "/work",
		Class: ClassHarnessError, NextStep: "step", Step: "session_new", ElapsedMS: 1500,
		Exit: Exit{Code: 3, Signal: "killed", ByEvener: true, Confirmed: true},
		Resolution: Resolution{
			Source: "path", RegistryPath: "/reg.toml", Connector: "pi-acp", ConnectorVersion: "1.0",
			Agent: "pi", AgentPath: "/bin/pi", Command: "/opt/pi", AgentRealPath: "/real/pi", Node: "/bin/node",
			Missing: &acpprofile.MissingFact{Program: "pi"}, LaunchBlocked: true,
			Shadowed: []acpprofile.Candidate{{Program: "pi", Path: "/other/pi"}}, RegistryError: "registry-error",
		},
		InitializeName:    "peer-agent",
		InitializeVersion: "1.2",
		AgentVersion:      "9.9",
		PATH:              "/bin", Account: "me", DeclaredEnv: []EnvName{{Name: "KEY", Set: true}},
		Peer: &PeerError{Message: "m"}, Stderr: "e", Error: "err",
	}
	full := reflect.ValueOf(d)
	for i := 0; i < full.NumField(); i++ {
		if full.Field(i).IsZero() {
			t.Fatalf("test fixture leaves %s zero", full.Type().Field(i).Name)
		}
	}
	// Resolution fields Summary keeps; any other field is Detail tier and must
	// not survive. A field added to Resolution fails the zero check below
	// until the fixture sets it, then fails the tier check until it is listed.
	keptResolution := map[string]bool{
		"Source": true, "RegistryPath": true, "Connector": true, "ConnectorVersion": true,
		"Agent": true, "AgentPath": true, "Command": true, "AgentRealPath": true,
		"Node": true, "Missing": true, "LaunchBlocked": true, "Shadowed": true,
	}
	resolution := reflect.ValueOf(d.Resolution)
	summarized := reflect.ValueOf(d.Summary().Resolution)
	for i := 0; i < resolution.NumField(); i++ {
		name := resolution.Type().Field(i).Name
		if resolution.Field(i).IsZero() {
			t.Fatalf("test fixture leaves Resolution.%s zero", name)
		}
		if kept := summarized.Field(i); keptResolution[name] {
			if !reflect.DeepEqual(kept.Interface(), resolution.Field(i).Interface()) {
				t.Fatalf("Summary dropped Resolution.%s", name)
			}
		} else if !kept.IsZero() {
			t.Fatalf("Summary kept Detail-tier Resolution.%s", name)
		}
	}
	s := d.Summary()
	if s.ID != d.ID || !s.Time.Equal(d.Time) || s.Launcher != d.Launcher || s.WorkingDir != d.WorkingDir ||
		s.Class != d.Class || s.NextStep != d.NextStep || s.Step != d.Step || s.ElapsedMS != d.ElapsedMS ||
		s.Exit != d.Exit ||
		s.InitializeName != d.InitializeName || s.InitializeVersion != d.InitializeVersion || s.AgentVersion != d.AgentVersion {
		t.Fatalf("Summary dropped a summary field: %+v", s)
	}
	if s.Resolution.RegistryError != "" || s.PATH != "" || s.Account != "" || s.DeclaredEnv != nil || s.Peer != nil || s.Stderr != "" || s.Error != "" {
		t.Fatalf("Summary kept a detail field: %+v", s)
	}
}
