package evener_test

import (
	"os"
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
	copyRepositoryFile(t, ".", fixture, ".tool-versions", 0o644)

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

	// A tracked script with no extension is held to the same rule through its
	// shebang; a script for another interpreter is not a shell script.
	gittest.Run(t, fixture, "rm", "-q", "--cached", "--", "scripts/bad.sh")
	if err := os.Remove(filepath.Join(fixture, "scripts", "bad.sh")); err != nil {
		t.Fatal(err)
	}
	hook := []byte("#!/bin/sh\nif [ \"$undefined_value\" = yes ]; then echo ok; fi\n")
	writeTestFile(t, filepath.Join(fixture, "scripts", "pre-commit"), hook, 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/pre-commit")
	python := []byte("#!/usr/bin/env python3\nif [ \"$undefined_value\" = yes ]; then echo ok; fi\n")
	writeTestFile(t, filepath.Join(fixture, "scripts", "tool"), python, 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/tool")
	if out, err := target("lint-shellcheck").CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted an extensionless sh script with an unassigned-variable warning:\n%s", out)
	}
	writeTestFile(t, filepath.Join(fixture, "scripts", "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o644)
	if out, err := target("lint-shellcheck").CombinedOutput(); err != nil {
		t.Fatalf("lint-shellcheck rejected a python script or a clean extensionless sh script: %v\n%s", err, out)
	}

	// A path with a space reaches shellcheck as one file, so a defect in it
	// fails the gate instead of slipping past a split lookup.
	writeTestFile(t, filepath.Join(fixture, "scripts", "bad script"), hook, 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/bad script")
	if out, err := target("lint-shellcheck").CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted an extensionless sh script whose path has a space:\n%s", out)
	}

	// The gate judges by the pinned shellcheck only: another version on PATH
	// reports a different set of warnings than CI's.
	other := filepath.Join(fixture, "other-shellcheck")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(other, "shellcheck"), []byte("#!/bin/sh\nprintf 'version: 0.0.0\\n'\n"), 0o755)
	cmd := target("lint-shellcheck")
	cmd.Env = append(cmd.Env, "PATH="+other+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck ran a shellcheck other than the pinned version:\n%s", out)
	}
}
