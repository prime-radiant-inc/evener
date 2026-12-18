package acpdiag

import (
	"strings"
	"testing"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
)

func TestRenderSummaryOmitsHarnessOutput(t *testing.T) {
	d := sampleDiagnostic()
	d.Stderr = "STDERR-MARKER"
	d.Peer = &acpclient.PeerError{Code: 1, Message: "PEER-MARKER"}
	d.PATH = "PATH-MARKER"
	d.Account = "ACCOUNT-MARKER"
	d.DeclaredEnv = []EnvName{{Name: "ENV-MARKER", Set: true}}

	summary := Render(d, TierSummary)
	detail := Render(d, TierDetail)
	for _, marker := range []string{"STDERR-MARKER", "PEER-MARKER", "PATH-MARKER", "ACCOUNT-MARKER", "ENV-MARKER"} {
		if strings.Contains(summary, marker) {
			t.Errorf("summary render contains %s", marker)
		}
		if !strings.Contains(detail, marker) {
			t.Errorf("detail render lacks %s", marker)
		}
	}
}

func TestRenderNamesMissingProgramAndInstallPointer(t *testing.T) {
	d := Diagnostic{
		Class: ClassProgramMissing,
		Resolution: Resolution{
			Missing:  &acpprofile.MissingFact{Program: "PROGRAM-MARKER", Install: "INSTALL-MARKER"},
			Shadowed: []acpprofile.Candidate{{Program: "pi", Path: "/opt/SHADOW-MARKER/pi", State: acpprofile.CandidateNotExecutable}},
		},
	}
	out := Render(d, TierSummary)
	for _, marker := range []string{"PROGRAM-MARKER", "INSTALL-MARKER", "SHADOW-MARKER"} {
		if !strings.Contains(out, marker) {
			t.Errorf("render lacks %s", marker)
		}
	}
}

func TestRenderEveryClassHasANextStep(t *testing.T) {
	for _, class := range []Class{
		ClassRegistryUnreadable, ClassNotEnabled, ClassProgramMissing, ClassConnectorUnavailable, ClassSpawnFailed,
		ClassLoginRequired, ClassProtocolMismatch, ClassHarnessError, ClassTimedOut, ClassExited, ClassUnknown,
	} {
		if nextStep(Diagnostic{Class: class}) == "" {
			t.Errorf("class %q has no next step", class)
		}
	}
}
