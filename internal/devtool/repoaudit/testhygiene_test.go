package repoaudit

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTestTree writes files, keyed on paths relative to a fresh tree root,
// and returns the root.
func writeTestTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const synctestImport = "\t\"testing/synctest\"\n"

func TestRealSleepCountExcludesSynctestBubblesAndNonTestFiles(t *testing.T) {
	t.Parallel()
	root := writeTestTree(t, map[string]string{
		"pkg/plain_test.go": "package pkg\n\nimport \"testing\"\nimport \"time\"\n\n" +
			"func TestPlain(t *testing.T) {\n\ttime.Sleep(time.Second)\n\t<-time.After(time.Second)\n}\n",
		"pkg/bubble_test.go": "package pkg\n\nimport (\n\t\"testing\"\n" + synctestImport + "\t\"time\"\n)\n\n" +
			"func TestBubble(t *testing.T) {\n\tsynctest.Test(t, func(t *testing.T) {\n\t\ttime.Sleep(time.Hour)\n\t\t<-time.After(time.Hour)\n\t})\n" +
			"\tsynctest.Run(func() { time.Sleep(time.Hour) })\n}\n",
		"pkg/aliased_test.go": "package pkg\n\nimport (\n\t\"testing\"\n\tclock \"testing/synctest\"\n\t\"time\"\n)\n\n" +
			"func TestAliased(t *testing.T) {\n\tclock.Test(t, func(t *testing.T) { time.Sleep(time.Hour) })\n\ttime.Sleep(time.Second)\n}\n",
		"pkg/timeout_test.go": "package pkg\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\n" +
			"func TestTimeout(t *testing.T) {\n\tselect {\n\tcase <-done:\n\tcase <-time.After(time.Second):\n\t\tt.Fatal(\"timeout\")\n\t}\n}\n\nvar done = make(chan struct{})\n",
		"pkg/testdata/fixture_test.go": "package fixture\n\nimport \"time\"\n\nvar _ = func() { time.Sleep(time.Second) }\n",
		"pkg/production.go":            "package pkg\n\nimport \"time\"\n\nfunc Wait() { time.Sleep(time.Second) }\n",
		// A bubble named by a helper in a sibling test file runs on the virtual
		// clock too; a name declared nowhere in the package is not a bubble.
		// A bubble named by a helper in a sibling test file runs on the virtual
		// clock too; a name declared nowhere in the package is not a bubble. The
		// body is read with its own file's imports, which the caller's file
		// does not share.
		"pkg/named_test.go": `package pkg

import (
	"testing"
	"testing/synctest"
)

func TestNamedBubble(t *testing.T) {
	synctest.Test(t, bubbleBody)
	synctest.Run(otherpkg.Body)
}
`,
		"pkg/named_body_test.go": `package pkg

import (
	clock "time"
	"testing"
)

func bubbleBody(t *testing.T) { clock.Sleep(clock.Hour) }
`,
	})
	counts, err := countTestHygieneSites(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := counts.realSleep; got != 3 {
		t.Fatalf("real sleeps outside a synctest bubble = %d, want 3 (two in plain_test.go, one in aliased_test.go; the named bubble body stays out)", got)
	}
}

func TestFuzzHomeCountCoversOnlyFuzzTargetBodies(t *testing.T) {
	t.Parallel()
	root := writeTestTree(t, map[string]string{
		"pkg/per_iteration_test.go": "package pkg\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
			"func FuzzParse(f *testing.F) {\n\tf.Fuzz(func(t *testing.T, in string) {\n\t\tt.Setenv(\"HOME\", t.TempDir())\n\t\tos.Setenv(\"HOME\", t.TempDir())\n\t\tt.Setenv(\"TMPDIR\", t.TempDir())\n\t})\n}\n",
		"pkg/per_test_test.go": "package pkg\n\nimport \"testing\"\n\n" +
			"func TestPerTest(t *testing.T) {\n\tt.Setenv(\"HOME\", t.TempDir())\n\tos.Setenv(\"HOME\", t.TempDir())\n}\n",
		"pkg/per_fuzz_run_test.go": "package pkg\n\nimport \"testing\"\n\n" +
			"func FuzzWholeRun(f *testing.F) {\n\tf.Setenv(\"HOME\", f.TempDir())\n\tf.Fuzz(func(t *testing.T, in string) { _ = in })\n}\n",
		// A target body named from a sibling test file is resolved.
		"pkg/named_target_test.go": `package pkg

import "testing"

func FuzzNamed(f *testing.F) { f.Fuzz(namedTarget) }
`,
		"pkg/named_target_body_test.go": `package pkg

import "testing"

func namedTarget(t *testing.T, in string) { t.Setenv("HOME", t.TempDir()) }
`,
	})
	counts, err := countTestHygieneSites(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := counts.fuzzHome; got != 3 {
		t.Fatalf("HOME forks inside fuzz target bodies = %d, want 3 (two in per_iteration_test.go, one in the named target body)", got)
	}
}

func TestErrorTextCountCoversErrorCallsAndOutputSelectors(t *testing.T) {
	t.Parallel()
	root := writeTestTree(t, map[string]string{
		"pkg/copy_test.go": `package pkg

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestCopy(t *testing.T) {
	err := do()
	cmd := exec.Command("true")
	res := result{}
	_ = strings.Contains(err.Error(), "not found")
	_ = strings.Contains(res.Err.Error(), "not found")
	_ = strings.Contains(cmd.Output(), "not found")
	_ = strings.Contains(cmd.CombinedOutput(), "not found")
	_ = strings.Contains(res.output, "not found")
	_ = strings.HasPrefix(err.Error(), "not found")
	_ = strings.EqualFold(res.output, "not found")
	_ = strings.Contains("not found", err.Error())
	_ = strings.Contains(res.stderr, "not found")
	_ = errors.Is(err, ErrNotFound)
	_ = err.Error() == "not found"
	_ = "not found" != res.Err.Error()
	_ = err.Error() == wantErr
	_ = do().Error() == "not found"
}

func do() error { return nil }

type result struct {
	output, stderr string
	Err error
}

var (
	ErrNotFound = errors.New("not found")
	wantErr string
)
`,
		// A non-test file with the same shape is not a test assertion.
		"pkg/helper.go": `package pkg

import "strings"

func matches(err error) bool { return strings.Contains(err.Error(), "not found") }
`,
	})
	counts, err := countTestHygieneSites(root)
	if err != nil {
		t.Fatal(err)
	}
	// Contains x5, HasPrefix, EqualFold, and three literal comparisons count;
	// the second-argument match, the stderr field, errors.Is, and the
	// comparison against a variable stay out.
	if got := counts.errorText; got != 10 {
		t.Fatalf("text matches over error or output = %d, want 10", got)
	}
}

func TestTestHygieneRatchetReportsBothDirections(t *testing.T) {
	t.Parallel()
	rule := testHygieneRule{what: "sites", pinned: 2, advice: "use a bubble"}
	var at audit
	rule.report(&at, 2)
	if len(at.findings) != 0 || len(at.notes) != 0 {
		t.Fatalf("a count equal to the pin reported findings %v notes %v", at.findings, at.notes)
	}
	var above audit
	rule.report(&above, 3)
	if len(above.findings) != 1 {
		t.Fatalf("a count above the pin reported findings %v, want one", above.findings)
	}
	var below audit
	rule.report(&below, 1)
	if len(below.findings) != 1 {
		t.Fatalf("a count below the pin reported findings %v, want one", below.findings)
	}
}

func TestTestHygieneChecksAreRegistered(t *testing.T) {
	t.Parallel()
	registered := map[string]bool{}
	for _, c := range checks {
		registered[c.name] = true
	}
	for _, name := range []string{"tests-real-sleep-ratchet", "tests-fuzz-home-ratchet", "tests-error-text-ratchet"} {
		if !registered[name] {
			t.Errorf("%s is not in checks", name)
		}
	}
}

func TestRealSleepRatchetFailsOnASleepingFixture(t *testing.T) {
	root := writeTestTree(t, map[string]string{
		"pkg/sleepy_test.go": "package pkg\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\n" +
			"func TestSleepy(t *testing.T) { time.Sleep(time.Second) }\n",
	})
	t.Chdir(root)
	pinned := realSleepRatchet.pinned
	realSleepRatchet.pinned = 0
	t.Cleanup(func() { realSleepRatchet.pinned = pinned })
	var a audit
	realSleepRatchet.check(&a)
	if len(a.findings) != 1 {
		t.Fatalf("a tree with one real sleep over a zero pin reported findings %v, want one", a.findings)
	}
}
