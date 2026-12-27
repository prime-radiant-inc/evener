package dev

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

// TestEnvNonNegativeInt pins the parse AGENT_SHARD_CONCURRENCY uses: zero is a
// legitimate value (it means "no limit"), unlike the positive-only budgets, and
// a malformed or negative value is refused by name.
func TestEnvNonNegativeInt(t *testing.T) {
	t.Run("unset takes the default", func(t *testing.T) {
		t.Setenv("EVENER_TEST_CONCURRENCY", "")
		if got, err := envNonNegativeInt("EVENER_TEST_CONCURRENCY", 5); err != nil || got != 5 {
			t.Fatalf("unset = (%d, %v), want (5, nil)", got, err)
		}
	})
	t.Run("zero is allowed", func(t *testing.T) {
		t.Setenv("EVENER_TEST_CONCURRENCY", "0")
		if got, err := envNonNegativeInt("EVENER_TEST_CONCURRENCY", 5); err != nil || got != 0 {
			t.Fatalf("0 = (%d, %v), want (0, nil)", got, err)
		}
	})
	t.Run("positive value wins", func(t *testing.T) {
		t.Setenv("EVENER_TEST_CONCURRENCY", "3")
		if got, err := envNonNegativeInt("EVENER_TEST_CONCURRENCY", 5); err != nil || got != 3 {
			t.Fatalf("3 = (%d, %v), want (3, nil)", got, err)
		}
	})
	for _, bad := range []string{"-1", "banana"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			t.Setenv("EVENER_TEST_CONCURRENCY", bad)
			got, err := envNonNegativeInt("EVENER_TEST_CONCURRENCY", 5)
			if err == nil {
				t.Fatalf("%q accepted as %d", bad, got)
			}
			if !strings.Contains(err.Error(), "EVENER_TEST_CONCURRENCY") {
				t.Fatalf("error %q does not name the variable", err)
			}
		})
	}
}

// TestSurveyArgsCarryParallelismAndSkip pins the survey's argument list: the
// parallelism the caller asks for must reach the test binary, and the skip and
// short passthroughs must stay attached.
func TestSurveyArgsCarryParallelismAndSkip(t *testing.T) {
	got := surveyArgs(2, "Flaky", true, nil)
	want := []string{"-test.count=1", "-test.parallel", "2", "-test.run", "^(Test|Example)", "-test.v", "-test.skip", "Flaky", "-test.short"}
	if !slices.Equal(got, want) {
		t.Fatalf("surveyArgs(2, Flaky, true) = %q, want %q", got, want)
	}
	got = surveyArgs(6, "", false, nil)
	want = []string{"-test.count=1", "-test.parallel", "6", "-test.run", "^(Test|Example)", "-test.v"}
	if !slices.Equal(got, want) {
		t.Fatalf("surveyArgs(6, \"\", false) = %q, want %q", got, want)
	}
	// The caller's -timeout reaches the survey, which is the longest single
	// run; -failfast does not, because a survey that stops early has measured
	// only part of the suite.
	got = surveyArgs(4, "", false, []string{"-test.timeout=20m", "-test.failfast", "-test.v"})
	want = []string{"-test.count=1", "-test.parallel", "4", "-test.run", "^(Test|Example)", "-test.v", "-test.timeout=20m"}
	if !slices.Equal(got, want) {
		t.Fatalf("surveyArgs with a -timeout = %q, want %q", got, want)
	}
	// A config built without runAgentShards leaves the field zero.
	got = surveyArgs(0, "", false, nil)
	want = []string{"-test.count=1", "-test.parallel", "6", "-test.run", "^(Test|Example)", "-test.v"}
	if !slices.Equal(got, want) {
		t.Fatalf("surveyArgs(0, \"\", false) = %q, want %q", got, want)
	}
}

// TestRunShardsScratchError covers the scratch.Acquire error path in runShards.
func TestRunShardsScratchError(t *testing.T) {
	// Set TMPDIR to a file (not a directory) so scratch.Acquire fails.
	conflict := filepath.Join(testfs.CanonicalTempDir(t), "notadir")
	if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", conflict)
	isolateToolchainEnv(t)
	var stdout, stderr bytes.Buffer
	cfg := shardsConfig{
		label: "agent", envPrefix: "AGENT", pkgDir: fixtureModule(t),
		count:    1,
		parallel: 1,
		stdout:   &stdout,
		stderr:   &stderr,
	}
	rc := runShards(cfg)
	if rc != 2 {
		t.Fatalf("runShards with bad TMPDIR = %d, want 2; stderr=%s", rc, stderr.String())
	}
	if !strings.Contains(stderr.String(), conflict) {
		t.Fatalf("stderr = %q, want the unusable TMPDIR %s named", stderr.String(), conflict)
	}
	if stdout.Len() != 0 {
		t.Fatalf("a run that never got scratch printed progress: %q", stdout.String())
	}
}
