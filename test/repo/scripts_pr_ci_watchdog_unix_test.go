//go:build unix

package evener_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// watchdogGHStub stands in for gh: it answers the PR lookup and the run lookup
// on stdout and writes GH_STUB_STDERR, suffixed with the call's first word, to
// stderr on every call, as gh does with notices that accompany a successful
// answer. The call whose first word is GH_STUB_FAILS exits 1 with no answer.
const watchdogGHStub = `#!/usr/bin/env bash
printf '%s-%s\n' "$GH_STUB_STDERR" "$1" >&2
if [ "$1" = "${GH_STUB_FAILS:-}" ]; then exit 1; fi
case "$1" in
pr) printf 'OPEN\tfeature\tmain\t%s\n' "$GH_STUB_HEAD" ;;
api) printf '.github/workflows/ci.yml\tpull_request\tsuccess\t77\thttps://example.test/runs/77\n' ;;
*) exit 1 ;;
esac
`

// runWatchdog checks ci.yml once against the stub gh, whose every call writes
// notice to stderr, and returns the script's stdout, stderr and exit status.
func runWatchdog(t *testing.T, notice, fails string) (stdout, stderr string, status int) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(watchdogGHStub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "scripts/ops/pr-ci-watchdog.sh", "--pr", "1", "--workflow", "ci.yml", "--wait", "0", "--dry-run")
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_STUB_HEAD="+strings.Repeat("a", 40),
		"GH_STUB_STDERR="+notice,
		"GH_STUB_FAILS="+fails,
	)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run pr-ci-watchdog.sh: %v", err)
		}
		status = exitErr.ExitCode()
	}
	return out.String(), errOut.String(), status
}

func TestPRCIWatchdogKeepsGHStderrOutOfItsAnswers(t *testing.T) {
	const notice = "stub-notice"
	stdout, stderr, status := runWatchdog(t, notice, "")
	if status != 0 {
		t.Fatalf("exit = %d, want 0 for a covered head\nstdout: %s\nstderr: %s", status, stdout, stderr)
	}
	if !strings.Contains(stdout, " run=77 ") {
		t.Errorf("stdout does not name the covering run:\n%s", stdout)
	}
	if strings.Contains(stdout, notice) {
		t.Errorf("gh's stderr was read as part of an answer:\n%s", stdout)
	}
}

func TestPRCIWatchdogReportsFailedGHLookups(t *testing.T) {
	for _, call := range []string{"pr", "api"} {
		t.Run(call, func(t *testing.T) {
			const cause = "stub-failure"
			stdout, stderr, status := runWatchdog(t, cause, call)
			if status != 2 {
				t.Errorf("exit = %d, want 2 for a failed lookup\nstdout: %s\nstderr: %s", status, stdout, stderr)
			}
			if !strings.Contains(stderr, cause+"-"+call) {
				t.Errorf("stderr dropped gh's own error:\n%s", stderr)
			}
		})
	}
}
