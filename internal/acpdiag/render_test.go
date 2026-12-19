package acpdiag

import (
	"strings"
	"testing"

	"primeradiant.com/evener/internal/acpprofile"
)

func TestRenderSummaryOmitsHarnessOutput(t *testing.T) {
	d := sampleDiagnostic()
	d.Stderr = "STDERR-MARKER"
	d.Peer = &PeerError{Code: 1, Message: "PEER-MARKER"}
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
	d.NextStep = NextStep(d)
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
	d := Diagnostic{Class: ClassSpawnFailed, Step: stepSpawn, Exit: Exit{Confirmed: true}}
	noExit := d
	noExit.Exit = Exit{}
	if Render(d) != Render(noExit) {
		t.Fatalf("spawn-step render reports an exit:\n%s\n%s", Render(d), Render(noExit))
	}

	ran := d
	ran.Step = "initialize"
	ranNoExit := ran
	ranNoExit.Exit = Exit{}
	if Render(ran) == Render(ranNoExit) {
		t.Fatal("control: an initialize-step render dropped the exit")
	}
}

func TestRenderEveryClassHasANextStep(t *testing.T) {
	for _, class := range []Class{
		ClassRegistryUnreadable, ClassNotEnabled, ClassProgramMissing, ClassConnectorUnavailable, ClassSpawnFailed,
		ClassLoginRequired, ClassProtocolMismatch, ClassHarnessError, ClassTimedOut, ClassExited, ClassUnknown,
	} {
		if NextStep(Diagnostic{Class: class}) == "" {
			t.Errorf("class %q has no next step", class)
		}
	}
}

func TestNextStepNamesTheProfile(t *testing.T) {
	for _, class := range []Class{ClassRegistryUnreadable, ClassHarnessError, ClassExited, ClassUnknown} {
		if step := NextStep(Diagnostic{ID: "office-7", Class: class}); !strings.Contains(step, "office-7") {
			t.Errorf("%s next step does not name the profile: %q", class, step)
		}
		if step := NextStep(Diagnostic{ID: "Bad;ID", Class: class}); strings.Contains(step, "Bad;ID") {
			t.Errorf("%s next step carries an invalid id: %q", class, step)
		}
	}
}

func TestNextStepHasNoMarkdownBackticks(t *testing.T) {
	for _, class := range []Class{
		ClassRegistryUnreadable, ClassNotEnabled, ClassProgramMissing, ClassConnectorUnavailable, ClassSpawnFailed,
		ClassLoginRequired, ClassProtocolMismatch, ClassHarnessError, ClassTimedOut, ClassExited, ClassUnknown,
	} {
		if step := NextStep(Diagnostic{ID: "office-7", Class: class}); strings.Contains(step, "`") {
			t.Errorf("class %q next step carries a backtick: %q", class, step)
		}
	}
}

func TestHeadlineOmitsElapsedThatRoundsToZero(t *testing.T) {
	at := func(ms int64) string {
		return headline(Diagnostic{Class: ClassTimedOut, Step: "initialize", ElapsedMS: ms})
	}
	if at(3) != at(0) {
		t.Errorf("sub-resolution elapsed changed the headline: %q vs %q", at(3), at(0))
	}
	if at(800) == at(0) {
		t.Errorf("control: a measurable elapsed did not change the headline: %q", at(800))
	}
}
