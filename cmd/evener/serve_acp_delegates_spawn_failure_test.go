package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
)

func TestSpawnFailureUnclassifiedErrorIsUnavailable(t *testing.T) {
	err := errors.New("no such profile")
	got := spawnFailure(err)
	if got.Status != acpdelegate.OutcomeFailed || got.Reason != "unavailable" || got.Error != err.Error() {
		t.Fatalf("spawnFailure(bare error) = %+v, want failed/unavailable/%q", got, err.Error())
	}
}

func TestSpawnFailureClassifiedLaunchCarriesClassAndSummaryText(t *testing.T) {
	const stderrMarker = "STDERR-MARKER-9f3a"
	diagnostic := acpdiag.Diagnostic{
		ID:     "diag-1",
		Class:  acpdiag.ClassSpawnFailed,
		Stderr: stderrMarker,
	}
	diagnostic.NextStep = acpdiag.NextStep(diagnostic)
	launch := acplaunch.WithDiagnostic(errors.New("launch failed"), diagnostic, true)
	got := spawnFailure(fmt.Errorf("wrapped: %w", launch))
	if got.Status != acpdelegate.OutcomeFailed || got.Reason != string(acpdiag.ClassSpawnFailed) {
		t.Fatalf("spawnFailure(launch error) = %+v, want failed/%s", got, acpdiag.ClassSpawnFailed)
	}
	if got.Error == "" || strings.Contains(got.Error, stderrMarker) {
		t.Fatalf("Error = %q, want non-empty text without harness output", got.Error)
	}
	if !strings.Contains(got.Error, acpdiag.NextStep(diagnostic)) {
		t.Fatalf("Error = %q, want the diagnostic's next step", got.Error)
	}
}
