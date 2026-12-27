package evener_test

import (
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
)

// TestLintShellcheckRejectsWarningDefect proves the lint-shellcheck recipe
// runs shellcheck at warning severity: a clean tracked script passes and a
// script with a clear warning-level defect fails the gate.
func TestLintShellcheckRejectsWarningDefect(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skipf("shellcheck is not on PATH (%v), so the gate cannot be exercised", err)
	}
	fixture, target := lintFixture(t)

	writeTestFile(t, filepath.Join(fixture, "scripts", "clean.sh"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' ok\n"), 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/clean.sh")
	if out, err := target("lint-shellcheck").CombinedOutput(); err != nil {
		t.Fatalf("lint-shellcheck rejected a clean script: %v\n%s", err, out)
	}

	writeTestFile(t, filepath.Join(fixture, "scripts", "bad.sh"), []byte("#!/usr/bin/env bash\nif [ \"$undefined_value\" = yes ]; then echo ok; fi\n"), 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/bad.sh")
	if out, err := target("lint-shellcheck").CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted a script with an unassigned-variable warning:\n%s", out)
	}
}
