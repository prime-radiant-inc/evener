package evener_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// TestLintShellcheckRejectsWarningDefect proves the lint-shellcheck recipe
// runs shellcheck at warning severity: a clean tracked script passes and a
// script with a clear warning-level defect fails the gate.
func TestLintShellcheckRejectsWarningDefect(t *testing.T) {
	// The fixture pins the shellcheck on PATH, whatever version a runner
	// holds, so the gate under test accepts it and the scripts' behavior
	// does not depend on the runner's version.
	have := shellcheckVersionOnPath(t)
	fixture, target := lintFixture(t)
	writeTestFile(t, filepath.Join(fixture, ".tool-versions"), []byte("shellcheck "+have+"\n"), 0o644)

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

	// A developer's own shellcheck configuration does not loosen the gate.
	home := filepath.Join(fixture, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, ".shellcheckrc"), []byte("disable=SC2154\n"), 0o644)
	cmd := target("lint-shellcheck")
	cmd.Env = append(cmd.Env, "HOME="+home)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted the warning under a home .shellcheckrc that disables it:\n%s", out)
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

	// An env -S shebang names the shell behind its options.
	writeTestFile(t, filepath.Join(fixture, "scripts", "pre-commit"), []byte("#!/usr/bin/env -S bash -e\nif [ \"$undefined_value\" = yes ]; then echo ok; fi\n"), 0o644)
	if out, err := target("lint-shellcheck").CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted an env -S bash script with an unassigned-variable warning:\n%s", out)
	}
	writeTestFile(t, filepath.Join(fixture, "scripts", "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o644)

	// A tracked script deleted from the working tree but not yet staged is
	// not one shellcheck can read.
	if err := os.Remove(filepath.Join(fixture, "scripts", "clean.sh")); err != nil {
		t.Fatal(err)
	}
	if out, err := target("lint-shellcheck").CombinedOutput(); err != nil {
		t.Fatalf("lint-shellcheck failed on a tracked script deleted from the working tree: %v\n%s", err, out)
	}

	// A tab separates shebang tokens as a space does.
	writeTestFile(t, filepath.Join(fixture, "scripts", "pre-commit"), []byte("#!/usr/bin/env\tbash\nif [ \"$undefined_value\" = yes ]; then echo ok; fi\n"), 0o644)
	if out, err := target("lint-shellcheck").CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted a tab-separated env bash script with an unassigned-variable warning:\n%s", out)
	}
	writeTestFile(t, filepath.Join(fixture, "scripts", "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o644)

	// Only the first line classifies an extensionless file: a data file that
	// happens to contain a shell shebang further down is not a shell script.
	embedder := []byte("# example scripts to try later\n#!/bin/bash\nif [ \"$undefined_value\" = yes ]; then echo ok; fi\n")
	writeTestFile(t, filepath.Join(fixture, "scripts", "embedder"), embedder, 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/embedder")
	if out, err := target("lint-shellcheck").CombinedOutput(); err != nil {
		t.Fatalf("lint-shellcheck treated an extensionless data file as a shell script: %v\n%s", err, out)
	}

	// A path with a space reaches shellcheck as one file, so a defect in it
	// fails the gate instead of slipping past a split lookup.
	writeTestFile(t, filepath.Join(fixture, "scripts", "bad script"), hook, 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/bad script")
	if out, err := target("lint-shellcheck").CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck accepted an extensionless sh script whose path has a space:\n%s", out)
	}
}

// TestLintShellcheckRefusesAnotherShellcheckVersion proves the gate judges by
// the version .tool-versions pins: a shellcheck reporting another version
// fails the gate even when every script is clean, and whether or not the
// pinned binary is installed.
func TestLintShellcheckRefusesAnotherShellcheckVersion(t *testing.T) {
	fixture, target := lintFixture(t)
	copyRepositoryFile(t, ".", fixture, ".tool-versions", 0o644)
	writeTestFile(t, filepath.Join(fixture, "scripts", "clean.sh"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' ok\n"), 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/clean.sh")

	other := filepath.Join(fixture, "other-shellcheck")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(other, "shellcheck"), []byte("#!/bin/sh\nprintf 'version: 0.0.0\\n'\n"), 0o755)
	cmd := target("lint-shellcheck")
	// A GOPATH without the installer's binary: the gate must refuse the
	// version on PATH, not fall back to one installed on this machine.
	cmd.Env = append(cmd.Env, "PATH="+other+string(os.PathListSeparator)+pathWithoutShellcheck(t), "GOPATH="+filepath.Join(fixture, "gopath"))
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("lint-shellcheck ran a shellcheck other than the pinned version:\n%s", out)
	}

	// make tools-shellcheck installs into GOPATH/bin; the gate uses that
	// binary when no shellcheck of the pinned version is on PATH.
	versions, err := os.ReadFile(filepath.Join(fixture, ".tool-versions"))
	if err != nil {
		t.Fatal(err)
	}
	var pin string
	for line := range strings.SplitSeq(string(versions), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "shellcheck" {
			pin = fields[1]
		}
	}
	if pin == "" {
		t.Fatal(".tool-versions names no shellcheck version")
	}
	bin := filepath.Join(fixture, "gopath", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(bin, "shellcheck"), []byte("#!/bin/sh\nprintf 'version: "+pin+"\\n'\n"), 0o755)
	cmd = target("lint-shellcheck")
	cmd.Env = append(cmd.Env, "PATH="+other+string(os.PathListSeparator)+pathWithoutShellcheck(t), "GOPATH="+filepath.Join(fixture, "gopath"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lint-shellcheck did not use the pinned shellcheck in GOPATH/bin: %v\n%s", err, out)
	}
}

// TestLintShellcheckUsesAPinnedShellcheckLaterOnPath proves the gate runs
// the first shellcheck of the pinned version on PATH, not only the first
// one: a PATH with an older version ahead of the pinned one passes.
func TestLintShellcheckUsesAPinnedShellcheckLaterOnPath(t *testing.T) {
	fixture, target := lintFixture(t)
	copyRepositoryFile(t, ".", fixture, ".tool-versions", 0o644)
	writeTestFile(t, filepath.Join(fixture, "scripts", "clean.sh"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' ok\n"), 0o644)
	gittest.Run(t, fixture, "add", "--", "scripts/clean.sh")

	older := filepath.Join(fixture, "older", "shellcheck")
	writeTestFile(t, older, []byte("#!/bin/sh\nprintf 'version: 0.0.0\\n'\n"), 0o755)
	have := shellcheckVersionOnPath(t)
	pinned := filepath.Join(fixture, "pinned", "shellcheck")
	writeTestFile(t, pinned, []byte("#!/bin/sh\nprintf 'version: "+have+"\\n'\n"), 0o755)

	cmd := target("lint-shellcheck")
	cmd.Env = append(cmd.Env,
		"PATH="+filepath.Dir(older)+string(os.PathListSeparator)+filepath.Dir(pinned)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GOPATH="+filepath.Join(fixture, "gopath"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lint-shellcheck did not run the pinned shellcheck behind an older one on PATH: %v\n%s", err, out)
	}
}

// pathWithoutShellcheck returns PATH without the entries that hold a
// shellcheck, so a test that places its own shellcheck first on PATH is the
// only one the gate can find.
func pathWithoutShellcheck(t *testing.T) string {
	t.Helper()
	var entries []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(dir, "shellcheck")); err == nil {
			continue
		}
		entries = append(entries, dir)
	}
	return strings.Join(entries, string(os.PathListSeparator))
}

// shellcheckVersionOnPath returns the version of the shellcheck on PATH, or
// skips the test when there is none, as the gate cannot be exercised.
func shellcheckVersionOnPath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skipf("shellcheck is not on PATH (%v), so the gate cannot be exercised", err)
	}
	version, err := exec.CommandContext(t.Context(), path, "--version").Output()
	if err != nil {
		t.Skipf("shellcheck --version failed (%v), so the gate cannot be exercised", err)
	}
	for line := range strings.SplitSeq(string(version), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "version:" {
			return fields[1]
		}
	}
	t.Skipf("shellcheck --version reported no version line, so the gate cannot be exercised")
	return ""
}
