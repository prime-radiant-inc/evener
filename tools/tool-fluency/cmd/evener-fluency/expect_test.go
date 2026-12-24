package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// unsandboxedChecks runs checks the way an operator's --sandbox off run does:
// through the probe's execution environment with no kernel confinement.
var unsandboxedChecks = runConfig{sandbox: "off", sandboxExplicit: true}

// checkPasses runs check in workDir under unsandboxedChecks and reports whether
// it passed and, when it did not, why.
func checkPasses(t *testing.T, workDir string, check checkSpec, timeout time.Duration) (bool, string) {
	t.Helper()
	env, dispose, err := checkEnvironment(unsandboxedChecks, probeFile{}, workDir)
	if err != nil {
		t.Fatalf("check environment: %v", err)
	}
	defer dispose()
	if f := runCheck(env, check, timeout); f != nil {
		return false, f.Detail
	}
	return true, ""
}

func TestEvaluateExpectationsReportsFailedChecks(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "ok.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	probe := probeFile{Expect: expectSpec{Checks: []checkSpec{
		{Name: "ok exists", Run: "test -f ok.txt"},
		{Name: "missing exists", Run: "test -f missing.txt"},
	}}}
	got := evaluateExpectations(unsandboxedChecks, work, probe, probeResult{})
	if len(got) != 1 || got[0].Category != "outcome" || got[0].Title != "check failed: missing exists" {
		t.Fatalf("findings = %+v, want one failed check named missing exists", got)
	}
}

// TestRunCheckStopsAHungCommand: a check that never exits fails as a timeout
// soon after its deadline, so one bad check cannot stall a run. The command
// is a chain, as many task checks are: bash cannot exec its last command in
// place, so the child holding the output pipe is not bash itself.
func TestRunCheckStopsAHungCommand(t *testing.T) {
	t.Parallel()
	start := time.Now()
	ok, detail := checkPasses(t, t.TempDir(), checkSpec{Name: "hang", Run: "sleep 30; true"}, 200*time.Millisecond)
	if ok || !strings.Contains(detail, "timed out") {
		t.Fatalf("runCheck = %v, %q; want a timeout failure", ok, detail)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("runCheck returned after %s for a 200ms timeout", elapsed)
	}
}

// TestRunCheckGradesAPipelineByItsLastCommand: a check such as
// `./bin/tool | head -n 1 | grep -qx want` passes on its last command's status.
// A producer that is still writing when head exits dies of SIGPIPE, and that
// says nothing about the agent's work. `yes` always dies that way.
func TestRunCheckGradesAPipelineByItsLastCommand(t *testing.T) {
	t.Parallel()
	if ok, detail := checkPasses(t, t.TempDir(), checkSpec{Name: "pipeline", Run: "yes | head -n 1 | grep -qx y"}, checkTimeout); !ok {
		t.Fatalf("a pipeline whose last command succeeds failed: %s", detail)
	}
	if ok, _ := checkPasses(t, t.TempDir(), checkSpec{Name: "pipeline", Run: "yes | head -n 1 | grep -qx n"}, checkTimeout); ok {
		t.Fatal("a pipeline whose last command fails passed")
	}
}

func TestEvaluateExpectationsCapsToolCalls(t *testing.T) {
	t.Parallel()
	probe := probeFile{Expect: expectSpec{MaxCalls: map[string]int{"job_status": 1}}}
	within := evaluateExpectations(unsandboxedChecks, t.TempDir(), probe, probeResult{CanonicalToolCounts: map[string]int{"job_status": 1}})
	over := evaluateExpectations(unsandboxedChecks, t.TempDir(), probe, probeResult{CanonicalToolCounts: map[string]int{"job_status": 3}})
	if len(within) != 0 {
		t.Fatalf("at the cap: findings = %+v, want none", within)
	}
	if len(over) != 1 || over[0].Category != "churn" {
		t.Fatalf("over the cap: findings = %+v, want one churn finding", over)
	}
}

func TestEvaluateExpectationsAllowToolErrors(t *testing.T) {
	t.Parallel()
	res := probeResult{ToolErrors: map[string]int{"read_file": 2}}
	strict := evaluateExpectations(unsandboxedChecks, t.TempDir(), probeFile{}, res)
	lenient := evaluateExpectations(unsandboxedChecks, t.TempDir(), probeFile{Expect: expectSpec{AllowToolErrors: true}}, res)
	if len(strict) != 1 || strict[0].Category != "arguments" {
		t.Fatalf("strict: findings = %+v, want one arguments finding", strict)
	}
	if len(lenient) != 0 {
		t.Fatalf("lenient: findings = %+v, want none", lenient)
	}
}
