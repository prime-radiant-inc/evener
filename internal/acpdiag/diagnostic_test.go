package acpdiag

import (
	"reflect"
	"testing"
	"time"
)

func TestSummaryHasNoDetail(t *testing.T) {
	d := Diagnostic{
		Class: ClassHarnessError, Step: "session_new", PATH: "/bin", Account: "me", NextStep: "step", Error: "err",
		DeclaredEnv: []EnvName{{Name: "KEY", Set: true}}, Peer: &PeerError{Message: "m"}, Stderr: "e",
	}
	wantResolution := d.Resolution
	wantResolution.RegistryError = ""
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
		Exit:              Exit{Code: 3, Signal: "killed", ByEvener: true, Confirmed: true},
		Resolution:        Resolution{Source: "path", Agent: "pi", AgentPath: "/bin/pi", RegistryError: "registry-error"},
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
	wantResolution := d.Resolution
	wantResolution.RegistryError = ""
	s := d.Summary()
	if s.ID != d.ID || !s.Time.Equal(d.Time) || s.Launcher != d.Launcher || s.WorkingDir != d.WorkingDir ||
		s.Class != d.Class || s.NextStep != d.NextStep || s.Step != d.Step || s.ElapsedMS != d.ElapsedMS ||
		s.Exit != d.Exit || !reflect.DeepEqual(s.Resolution, wantResolution) ||
		s.InitializeName != d.InitializeName || s.InitializeVersion != d.InitializeVersion || s.AgentVersion != d.AgentVersion {
		t.Fatalf("Summary dropped a summary field: %+v", s)
	}
	if s.Resolution.RegistryError != "" || s.PATH != "" || s.Account != "" || s.DeclaredEnv != nil || s.Peer != nil || s.Stderr != "" || s.Error != "" {
		t.Fatalf("Summary kept a detail field: %+v", s)
	}
}
