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

	summary := Render(d.Summary())
	detail := Render(d)
	for _, marker := range []string{"STDERR-MARKER", "PEER-MARKER", "PATH-MARKER", "ACCOUNT-MARKER", "ENV-MARKER"} {
		if strings.Contains(summary, marker) {
			t.Errorf("summary render contains %s", marker)
		}
		if !strings.Contains(detail, marker) {
			t.Errorf("detail render lacks %s", marker)
		}
	}
}

func TestRenderShowsErrorOnlyAtDetail(t *testing.T) {
	d := Diagnostic{Class: ClassUnknown, Error: "ERROR-MARKER", NextStep: "NEXT-MARKER", Resolution: Resolution{Command: "COMMAND-MARKER"}}
	summary, detail := Render(d.Summary()), Render(d)
	if strings.Contains(summary, "ERROR-MARKER") || !strings.Contains(detail, "ERROR-MARKER") {
		t.Fatalf("error tiers wrong:\n%s\n%s", summary, detail)
	}
	for _, out := range []string{summary, detail} {
		if !strings.Contains(out, "NEXT-MARKER") || !strings.Contains(out, "COMMAND-MARKER") {
			t.Fatalf("render lacks the next step or command:\n%s", out)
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
	d.NextStep = nextStep(d)
	out := Render(d.Summary())
	for _, marker := range []string{"PROGRAM-MARKER", "INSTALL-MARKER", "SHADOW-MARKER"} {
		if !strings.Contains(out, marker) {
			t.Errorf("render lacks %s", marker)
		}
	}
}

// A launch that failed to spawn has no process, so its confirmed teardown is
// not an exit status. The control step shows the same exit does render for a
// process that ran.
func TestRenderReportsNoExitForSpawnFailure(t *testing.T) {
	d := Diagnostic{Class: ClassSpawnFailed, Step: string(acpclient.StepSpawn), Exit: acpclient.Exit{Confirmed: true}}
	noExit := d
	noExit.Exit = acpclient.Exit{}
	if Render(d) != Render(noExit) {
		t.Fatalf("spawn-step render reports an exit:\n%s\n%s", Render(d), Render(noExit))
	}

	ran := d
	ran.Step = string(acpclient.StepInitialize)
	ranNoExit := ran
	ranNoExit.Exit = acpclient.Exit{}
	if Render(ran) == Render(ranNoExit) {
		t.Fatal("control: an initialize-step render dropped the exit")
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

func TestNextStepNamesTheProfile(t *testing.T) {
	for _, class := range []Class{ClassRegistryUnreadable, ClassHarnessError, ClassExited, ClassUnknown} {
		if step := nextStep(Diagnostic{ID: "office-7", Class: class}); !strings.Contains(step, "office-7") {
			t.Errorf("%s next step does not name the profile: %q", class, step)
		}
		if step := nextStep(Diagnostic{ID: "Bad;ID", Class: class}); strings.Contains(step, "Bad;ID") {
			t.Errorf("%s next step carries an invalid id: %q", class, step)
		}
	}
}
