package repoaudit

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// writeTestTree writes files, keyed on paths relative to a fresh git
// repository's root, and returns the root: the ratchets count the files git
// inventories, so the files stay untracked, as a new file would be.
func writeTestTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		testfs.WriteFile(t, filepath.Join(root, filepath.FromSlash(rel)), content)
	}
	git := func(args ...string) { gittest.Run(t, root, args...) }
	git("init", "-q")
	// The inventory ignores by the repository's own rules, not by a
	// developer's global ignore file.
	git("config", "core.excludesFile", os.DevNull)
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
			"\tsynctest.Test(t, func(*testing.T) { time.Sleep(time.Hour) })\n}\n",
		"pkg/aliased_test.go": "package pkg\n\nimport (\n\t\"testing\"\n\tclock \"testing/synctest\"\n\t\"time\"\n)\n\n" +
			"func TestAliased(t *testing.T) {\n\tclock.Test(t, func(t *testing.T) { time.Sleep(time.Hour) })\n\ttime.Sleep(time.Second)\n}\n",
		"pkg/timeout_test.go": "package pkg\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\n" +
			"func TestTimeout(t *testing.T) {\n\tselect {\n\tcase <-done:\n\tcase <-time.After(time.Second):\n\t\tt.Fatal(\"timeout\")\n\t}\n}\n\nvar done = make(chan struct{})\n",
		"pkg/testdata/fixture_test.go": "package fixture\n\nimport \"time\"\n\nvar _ = func() { time.Sleep(time.Second) }\n",
		"pkg/production.go":            "package pkg\n\nimport \"time\"\n\nfunc Wait() { time.Sleep(time.Second) }\n",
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
	synctest.Test(t, otherpkg.Body)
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
	out, _ := cmd.Output()
	combined, _ := cmd.CombinedOutput()
	parsed := res.Output()
	_ = strings.Contains(string(out), "not found")
	_ = strings.HasPrefix(string(combined), "not found")
	_ = strings.Contains(parsed, "not found")
	_ = strings.Contains(res.output, "fixture bytes")
	_ = strings.HasPrefix(err.Error(), "not found")
	_ = strings.EqualFold(res.payload, "not found")
	_ = strings.Contains(err.Error(), encoded)
	_ = strings.Contains(err.Error(), "")
	phrase := "not found"
	_ = strings.Contains(res.output, phrase)
	_ = strings.Contains(got.out, "fixture bytes")
	_ = strings.Contains("not found", err.Error())
	_ = strings.Contains(res.stderr, "not found")
	_ = errors.Is(err, ErrNotFound)
	_ = err.Error() == "not found"
	_ = "not found" != res.Err.Error()
	_ = err.Error() == wantErr
	_ = do().Error() == "not found"
	_ = res.output != ""
	_ = err.Error() == ""
}

var encoded string

func do() error { return nil }

type result struct {
	output, stderr, payload string
	Err error
}

// Output returns a parsed object, not a command's captured text.
func (result) Output() string { return "" }

type capture struct {
	out string
}

var got capture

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
	// Contains x3, HasPrefix x2, and three literal comparisons count: the
	// error's prose, and a capture assigned from Output or CombinedOutput. The
	// second-argument match, a match argument that is an unbound variable or
	// "", an Output or payload field holding data rather than a command's
	// capture (even a field spelled like a capture's name, or a single-result
	// method named Output), the stderr field, errors.Is, the comparison against a variable,
	// and the comparisons with "" stay out.
	if got := counts.errorText; got != 8 {
		t.Fatalf("text matches over error or output = %d, want 8", got)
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

func TestTestHygieneRatchetsAreRegistered(t *testing.T) {
	t.Parallel()
	for _, c := range checks {
		if c.name == "test-hygiene-ratchets" {
			return
		}
	}
	t.Errorf("test-hygiene-ratchets is not in checks")
}

// TestHygieneCountsIgnoreAmbientRepositorySelection proves the inventory
// reads the fixture's own repository even when the environment selects
// another one, as a worktree wrapper's exported GIT_DIR does.
func TestHygieneCountsIgnoreAmbientRepositorySelection(t *testing.T) {
	sleepy := "package pkg\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSleepy(t *testing.T) { time.Sleep(time.Second) }\n"
	fixture := writeTestTree(t, map[string]string{"pkg/sleepy_test.go": sleepy})
	other := writeTestTree(t, map[string]string{"elsewhere/quiet_test.go": "package elsewhere\n"})
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	counts, err := countTestHygieneSites(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if got := counts.realSleep; got != 1 {
		t.Fatalf("real sleeps = %d, want 1 from the fixture's own repository", got)
	}
}

func TestHygieneCountsLeaveOutGitIgnoredTestTrees(t *testing.T) {
	t.Parallel()
	sleepy := "package pkg\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSleepy(t *testing.T) { time.Sleep(time.Second) }\n"
	counts, err := countTestHygieneSites(writeTestTree(t, map[string]string{
		".gitignore":             "inspo/\n",
		"pkg/sleepy_test.go":     sleepy,
		"inspo/pkg/copy_test.go": sleepy,
		"testdata/top_test.go":   sleepy,
	}))
	if err != nil {
		t.Fatal(err)
	}
	// A reference checkout under an ignored tree and a fixture under
	// testdata are not the repository's tests, so only the tracked-tree
	// sleep counts.
	if got := counts.realSleep; got != 1 {
		t.Fatalf("real sleeps = %d, want 1", got)
	}
}

func TestTestHygieneRatchetsReportASleepingFixture(t *testing.T) {
	root := writeTestTree(t, map[string]string{
		"pkg/sleepy_test.go": "package pkg\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\n" +
			"func TestSleepy(t *testing.T) { time.Sleep(time.Second) }\n",
	})
	t.Chdir(root)
	// Every pin drops to zero, so the fixture's one real sleep is the only
	// count above its pin; the other two patterns count zero against zero.
	for i := range testHygieneRules {
		rule := &testHygieneRules[i]
		pinned := rule.pinned
		rule.pinned = 0
		t.Cleanup(func() { rule.pinned = pinned })
	}
	var a audit
	testHygieneRatchets(&a)
	if len(a.findings) != 1 {
		t.Fatalf("a tree with one real sleep over zero pins reported findings %v, want one", a.findings)
	}
}
