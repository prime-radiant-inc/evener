package acplaunch

import (
	"errors"
	"fmt"
	"os/exec"
	"testing"

	"primeradiant.com/evener/internal/acpdiag"
)

func TestDiagnosedErrorKeepsTheChain(t *testing.T) {
	d := acpdiag.Diagnostic{ID: "pi", Class: acpdiag.ClassHarnessError}
	exitErr := &exec.ExitError{}
	base := fmt.Errorf("boom: %w", exitErr)
	err := WithDiagnostic(base, d, true)
	if got, ok := DiagnosticOf(fmt.Errorf("outer: %w", err)); !ok || got.ID != "pi" {
		t.Fatalf("DiagnosticOf = %+v, %t", got, ok)
	}
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatal("the wrapped error was lost behind the diagnostic")
	}
	if err.Error() != base.Error() {
		t.Fatalf("message changed: %q", err.Error())
	}
	if same := WithDiagnostic(base, d, false); !errors.Is(same, base) {
		t.Fatal("not ok must return the error unchanged")
	}
	if _, ok := DiagnosticOf(base); ok {
		t.Fatal("an error with no diagnostic reported one")
	}
}
