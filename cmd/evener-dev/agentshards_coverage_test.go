package dev

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// writeSurveyLog writes content to a fresh file and returns its path.
func writeSurveyLog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "survey.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// replayLines is replaySurveyFailures' output as lines, nil when it wrote
// nothing.
func replayLines(t *testing.T, path string, blocks int) []string {
	t.Helper()
	var sb strings.Builder
	replaySurveyFailures(&sb, path, blocks)
	if sb.Len() == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(sb.String(), "\n"), "\n")
}

// TestReplaySurveyFailuresMissingFile covers the read-error path: a log that
// is not there writes nothing at all rather than a stray error.
func TestReplaySurveyFailuresMissingFile(t *testing.T) {
	if got := replayLines(t, filepath.Join(t.TempDir(), "nonexistent"), 10); got != nil {
		t.Fatalf("a missing survey log should write nothing, got %q", got)
	}
}

// TestReplaySurveyFailuresShowsAssertionContext is the issue #2121 contract:
// the excerpt carries the failing test's own output, not just its name. The
// assertion lines sit above the verdict (that is where t.Fatal writes them),
// a subtest's verdict is indented output of its parent, and a green test's
// logged noise stays out of the block entirely.
func TestReplaySurveyFailuresShowsAssertionContext(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestWrong\n"+
			"    thing_test.go:9: first line of the failure\n"+
			"    thing_test.go:10: the assertion that matters\n"+
			"--- FAIL: TestWrong (0.01s)\n"+
			"    --- FAIL: TestWrong/sub (0.01s)\n"+
			"=== RUN   TestGreen\n"+
			"    thing_test.go:30: green noise\n"+
			"--- PASS: TestGreen (0.00s)\n"+
			"ok  \tpkg\t0.01s\n")
	want := []string{
		"    thing_test.go:9: first line of the failure",
		"    thing_test.go:10: the assertion that matters",
		"--- FAIL: TestWrong (0.01s)",
		"    --- FAIL: TestWrong/sub (0.01s)",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("replayed %q, want %q", got, want)
	}
}

// TestReplaySurveyFailuresFindsParentAssertionThroughSubtests is the issue
// #2121 regression in Go 1.27's order: the parent assertion precedes a
// subtest's source diagnostics, the parent FAIL follows them, and the
// subtest's buffered verdict follows the parent marker. The parent assertion
// is outside the marker's nearby framework-delimited window, but must still
// reach the survey summary.
func TestReplaySurveyFailuresFindsParentAssertionThroughSubtests(t *testing.T) {
	for _, tc := range []struct {
		name      string
		assertion string
	}{
		{"TestRetirementTreeSettleDrainsPendingRootAttention", "    retirement_test.go:42: pending root attention was not drained"},
		{"TestRetirementDelegateIdleEntrypointsClaimFirst", "    retirement_test.go:84: first idle entrypoint did not claim"},
	} {
		var log strings.Builder
		fmt.Fprintf(&log, "=== RUN   %s\n", tc.name)
		log.WriteString(tc.assertion + "\n")
		fmt.Fprintf(&log, "=== RUN   %s/subtest\n", tc.name)
		for i := range surveyContextBefore + 1 {
			_, _ = fmt.Fprintf(&log, "    subtest_test.go:%d: subtest diagnostic\n", i+1)
		}
		fmt.Fprintf(&log, "--- FAIL: %s (0.00s)\n", tc.name)
		fmt.Fprintf(&log, "    --- FAIL: %s/subtest (0.00s)\n", tc.name)

		gotLines := replayLines(t, writeSurveyLog(t, log.String()), 10)
		got := strings.Join(gotLines, "\n")
		if !strings.Contains(got, tc.assertion) {
			t.Errorf("%s parent assertion was omitted from replay: %q", tc.name, got)
		}
		if len(gotLines) > surveyContextBefore+2 {
			t.Errorf("%s replayed %d lines, want at most %d", tc.name, len(gotLines), surveyContextBefore+2)
		}
	}
}

// TestReplaySurveyFailuresExpandedBlockKeepsAfterContext covers the expanded
// parent path: its after-context can contain an indented nested failure, which
// must not be skipped when the expansion selects older parent diagnostics.
func TestReplaySurveyFailuresExpandedBlockKeepsAfterContext(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"    parent_test.go:42: parent assertion\n"+
			"=== RUN   TestParent/subtest\n"+
			"--- PASS: TestParent/subtest (0.00s)\n"+
			"--- FAIL: TestParent (0.00s)\n"+
			"    --- FAIL: TestParent/subtest (0.00s)\n"+
			"        child_test.go:9: nested assertion\n"+
			"=== RUN   TestNext\n")

	want := []string{
		"    parent_test.go:42: parent assertion",
		"--- FAIL: TestParent (0.00s)",
		"    --- FAIL: TestParent/subtest (0.00s)",
		"        child_test.go:9: nested assertion",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("expanded failure replayed %q, want parent and nested diagnostics %q", got, want)
	}
}

// TestReplaySurveyFailuresKeepsEveryRunningTestOfATimeout covers a survey the
// test timeout ended. The panic's own message lists every test still running,
// one indented line each, and that list is the only thing in the log naming
// the hung test: a survey running many tests at once lists more of them than a
// block's after-context holds.
func TestReplaySurveyFailuresKeepsEveryRunningTestOfATimeout(t *testing.T) {
	var log strings.Builder
	log.WriteString("=== RUN   TestEarlier\n--- PASS: TestEarlier (0.00s)\n")
	log.WriteString("panic: test timed out after 10m0s\n\trunning tests:\n")
	var running []string
	for i := range surveyContextAfter + 4 {
		name := fmt.Sprintf("TestRunning%02d", i)
		running = append(running, name)
		fmt.Fprintf(&log, "\t\t%s (10m0s)\n", name)
	}
	log.WriteString("\ngoroutine 1 [running]:\ntesting.(*M).startAlarm.func1()\n\t/go/src/testing/testing.go:2959 +0x1\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	for _, name := range running {
		if !strings.Contains(got, name) {
			t.Fatalf("timeout excerpt dropped running test %s:\n%s", name, got)
		}
	}
}

// TestReplaySurveyFailuresPrefersLateParentAssertion covers a parallel log in
// which earlier diagnostics from the parent or its subtests precede the
// parent's assertion, while another test's verdict sits immediately before
// the parent's verdict. The later assertion is the useful failure detail.
func TestReplaySurveyFailuresPrefersLateParentAssertion(t *testing.T) {
	const assertion = "    parent_test.go:99: late parent assertion"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "    child_test.go:%d: earlier diagnostic\n", i+1)
	}
	log.WriteString(assertion + "\n")
	log.WriteString("=== RUN   TestParallelSibling\n")
	log.WriteString("--- PASS: TestParallelSibling (0.00s)\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("late parent assertion was omitted from replay: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsParentAssertionAheadOfNestedDiagnostics covers
// source-located t.Log/t.Error output from a nested subtest. Those lines are
// newer than the parent's assertion, but the parent assertion must still win
// a bounded diagnostic excerpt.
func TestReplaySurveyFailuresKeepsParentAssertionAheadOfNestedDiagnostics(t *testing.T) {
	const assertion = "    parent_test.go:99: parent assertion before nested output"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== RUN   TestParent/subtest\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "    nested_test.go:%d: nested diagnostic\n", i+1)
	}
	log.WriteString("--- PASS: TestParent/subtest (0.00s)\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was crowded out by nested diagnostics: %q", got)
	}
}

func TestReplaySurveyFailuresExpandsAfterEarlierFailureBlock(t *testing.T) {
	const assertion = "    parent_test.go:99: parent assertion before sibling failure"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== RUN   TestSibling\n")
	log.WriteString("    sibling_test.go:1: sibling output\n")
	log.WriteString("--- FAIL: TestSibling (0.00s)\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was omitted after an earlier failure block: %q", got)
	}
}

func TestReplaySurveyFailuresDoesNotRepeatEarlierExpandedContext(t *testing.T) {
	const assertion = "    parent_test.go:99: parent assertion before sibling failure"
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"=== RUN   TestSibling\n"+
			"=== NAME  TestParent\n"+
			assertion+"\n"+
			"--- FAIL: TestSibling (0.00s)\n"+
			"--- FAIL: TestParent (0.00s)\n")

	got := replayLines(t, path, 10)
	count := 0
	for _, line := range got {
		if line == assertion {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("parent assertion occurred %d times after overlapping failure expansion: %q", count, got)
	}
	if !slices.Equal(got, []string{
		"--- FAIL: TestSibling (0.00s)",
		assertion,
		"--- FAIL: TestParent (0.00s)",
	}) {
		t.Fatalf("replayed overlapping failures as %q, want each assertion beside its owning marker", got)
	}
}

func TestReplaySurveyFailuresKeepsFallbackContextAtBlockLimit(t *testing.T) {
	const assertion = "    parent_test.go:5: parent assertion at block limit"
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"=== RUN   TestSibling\n"+
			"=== NAME  TestParent\n"+
			assertion+"\n"+
			"--- FAIL: TestSibling (0.00s)\n"+
			"=== NAME  TestParent\n"+
			"--- FAIL: TestParent (0.00s)\n")

	got := replayLines(t, path, 1)
	count := 0
	for _, line := range got {
		if line == assertion {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("parent assertion occurred %d times at the block limit: %q", count, got)
	}
}

func TestReplaySurveyFailuresKeepsDeferredLinesAndLaterAssertion(t *testing.T) {
	const assertion = "    parent_test.go:99: real assertion"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestSibling\n")
	log.WriteString("=== NAME  TestParent\n")
	for i := 1; i <= surveyContextBefore; i++ {
		fmt.Fprintf(&log, "    parent output line %d\n", i)
	}
	log.WriteString("--- FAIL: TestSibling (0.00s)\n")
	log.WriteString("=== NAME  TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := replayLines(t, writeSurveyLog(t, log.String()), 10)
	assertionCount := 0
	for _, line := range got {
		if line == assertion {
			assertionCount++
		}
	}
	if assertionCount != 1 {
		t.Fatalf("parent assertion occurred %d times: %q", assertionCount, got)
	}
	for i := 1; i <= surveyContextBefore; i++ {
		line := fmt.Sprintf("parent output line %d", i)
		fullLine := "    " + line
		count := 0
		for _, gotLine := range got {
			if gotLine == fullLine {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("deferred parent line %q occurred %d times: %q", line, count, got)
		}
	}
}

func TestReplaySurveyFailuresDefersFailedChildDiagnosticToParent(t *testing.T) {
	const childDiagnostic = "    child_test.go:7: failed child assertion"
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"=== RUN   TestSibling\n"+
			"=== NAME  TestParent/child\n"+
			childDiagnostic+"\n"+
			"--- FAIL: TestSibling (0.00s)\n"+
			"--- FAIL: TestParent (0.00s)\n")

	got := replayLines(t, path, 10)
	want := []string{
		"--- FAIL: TestSibling (0.00s)",
		childDiagnostic,
		"--- FAIL: TestParent (0.00s)",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("replayed %q, want child diagnostic beside parent failure %q", got, want)
	}
}

func TestReplaySurveyFailuresKeepsChildDiagnosticBeforeRepeatedParentRun(t *testing.T) {
	const childDiagnostic = "    child_test.go:7: failed child assertion"
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"=== RUN   TestSibling\n"+
			"=== NAME  TestParent/child\n"+
			childDiagnostic+"\n"+
			"--- FAIL: TestSibling (0.00s)\n"+
			"=== RUN   TestParent\n"+
			"=== NAME  TestParent\n"+
			"    parent_test.go:8: later parent output\n"+
			"--- FAIL: TestParent (0.00s)\n")

	got := replayLines(t, path, 10)
	want := []string{
		childDiagnostic,
		"--- FAIL: TestSibling (0.00s)",
		"    parent_test.go:8: later parent output",
		"--- FAIL: TestParent (0.00s)",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("replayed %q, want child diagnostic before the repeated parent run %q", got, want)
	}
}

func TestReplaySurveyFailuresKeepsUnselectedSiblingContext(t *testing.T) {
	const siblingDiagnostic = "    sibling_test.go:2: sibling assertion S"
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"=== RUN   TestSibling\n"+
			"=== NAME  TestParent\n"+
			"    parent_test.go:1: parent assertion A\n"+
			"=== NAME  TestSibling\n"+
			siblingDiagnostic+"\n"+
			"--- FAIL: TestParent (0.00s)\n"+
			"=== NAME  TestSibling\n"+
			"    sibling_test.go:3: sibling assertion T\n"+
			"--- FAIL: TestSibling (0.00s)\n")

	got := replayLines(t, path, 10)
	count := 0
	for _, line := range got {
		if line == siblingDiagnostic {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("unselected sibling diagnostic occurred %d times: %q", count, got)
	}
}

// TestReplaySurveyFailuresSeparatesInterleavedSiblingDiagnostics covers the
// top-level parallel shape from go test -v: a sibling resumes after the
// parent's assertion, emits source-located diagnostics, passes, and the
// parent then fails. The sibling's newer lines must not claim the parent slot.
func TestReplaySurveyFailuresSeparatesInterleavedSiblingDiagnostics(t *testing.T) {
	const assertion = "    parent_test.go:99: parent assertion before sibling output"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== PAUSE TestParent\n")
	log.WriteString("=== RUN   TestSibling\n")
	log.WriteString("=== PAUSE TestSibling\n")
	log.WriteString("=== CONT  TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== CONT  TestSibling\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "    sibling_test.go:%d: sibling diagnostic\n", i+1)
	}
	log.WriteString("--- PASS: TestSibling (0.00s)\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was crowded out by sibling diagnostics: %q", got)
	}
}

// TestReplaySurveyFailuresUsesNameFrameForSiblingOwnership covers Go 1.27's
// real parallel shape: a sibling emits a diagnostic, testing switches output
// ownership with NAME, and the parent emits its assertion before more sibling
// diagnostics. The parent assertion must survive, while the first sibling
// diagnostic must not be promoted into the parent's diagnostic budget.
func TestReplaySurveyFailuresUsesNameFrameForSiblingOwnership(t *testing.T) {
	const (
		firstSibling = "    sibling_test.go:1: first sibling diagnostic"
		assertion    = "    parent_test.go:99: parent assertion after NAME"
	)
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== PAUSE TestParent\n")
	log.WriteString("=== RUN   TestSibling\n")
	log.WriteString("=== PAUSE TestSibling\n")
	log.WriteString("=== CONT  TestParent\n")
	log.WriteString("=== CONT  TestSibling\n")
	log.WriteString(firstSibling + "\n")
	log.WriteString("=== NAME  TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== NAME  TestSibling\n")
	for i := range surveyContextBefore + 1 {
		fmt.Fprintf(&log, "    sibling_test.go:%d: later sibling diagnostic\n", i+2)
	}
	log.WriteString("--- PASS: TestSibling (0.00s)\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was omitted after NAME frame: %q", got)
	}
	if strings.Contains(got, firstSibling) {
		t.Fatalf("first sibling diagnostic was favored as parent output: %q", got)
	}
	if strings.Contains(got, "later sibling diagnostic") {
		t.Fatalf("later sibling diagnostic was backfilled into parent output: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsChildDiagnosticAcrossSiblingName covers a
// child failure whose diagnostic is separated from the parent's verdict by a
// sibling's NAME-owned output. The child diagnostic is still the useful
// context even though the nearby ordinary window contains only the sibling.
func TestReplaySurveyFailuresKeepsChildDiagnosticAcrossSiblingName(t *testing.T) {
	const (
		childDiagnostic = "    child_test.go:5: child failure"
		siblingOutput   = "    sibling_test.go:1: sibling output"
	)
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString(childDiagnostic + "\n")
	log.WriteString("=== NAME  TestSibling\n")
	log.WriteString(siblingOutput + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/child (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("child diagnostic was omitted across sibling NAME output: %q", got)
	}
	if strings.Contains(got, siblingOutput) {
		t.Fatalf("sibling output was promoted into parent failure context: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsEarlierFailedChildDiagnostic covers a parent
// whose later passing child owns the ordinary context nearest the parent
// verdict. The earlier failed child's diagnostic must still reach the excerpt.
func TestReplaySurveyFailuresKeepsEarlierFailedChildDiagnostic(t *testing.T) {
	const (
		parentDiagnostic       = "    parent_test.go:3: using fixture x"
		newestParentDiagnostic = "    parent_test.go:4: using fixture y"
		childDiagnostic        = "    child_test.go:5: child failure"
	)
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(parentDiagnostic + "\n")
	log.WriteString(newestParentDiagnostic + "\n")
	log.WriteString("=== RUN   TestParent/child1\n")
	log.WriteString(childDiagnostic + "\n")
	log.WriteString("=== RUN   TestParent/child2\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "    child_test.go:%d: passing child log\n", i+9)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/child1 (0.00s)\n")
	log.WriteString("    --- PASS: TestParent/child2 (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, newestParentDiagnostic) {
		t.Fatalf("newest parent diagnostic was omitted behind later child output: %q", got)
	}
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("earlier failed child diagnostic was omitted behind later child output: %q", got)
	}
}

func TestReplaySurveyFailuresKeepsOrdinaryChildDiffWhenReservingDiagnostics(t *testing.T) {
	const (
		parentDiagnostic = "    parent_test.go:3: parent assertion"
		childDiagnostic  = "    child_test.go:10: mismatch (-want +got)"
	)
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(parentDiagnostic + "\n")
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString(childDiagnostic + "\n")
	for i := 1; i <= surveyContextBefore-1; i++ {
		fmt.Fprintf(&log, "    diff line %d\n", i)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/child (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, parentDiagnostic) {
		t.Fatalf("parent diagnostic was omitted from replay: %q", got)
	}
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("failed-child diagnostic was omitted from replay: %q", got)
	}
	for i := 2; i <= surveyContextBefore-1; i++ {
		line := fmt.Sprintf("diff line %d", i)
		if !strings.Contains(got, line) {
			t.Fatalf("ordinary child diff line %q was omitted from replay: %q", line, got)
		}
	}
	if strings.Contains(got, "diff line 1") {
		t.Fatalf("oldest child diff line should yield to the parent and child diagnostics: %q", got)
	}
}

func TestReplaySurveyFailuresKeepsFullOrdinaryTailWithoutParentDiagnostic(t *testing.T) {
	const childDiagnostic = "    child_test.go:10: mismatch (-want +got)"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestParent/sibling\n")
	log.WriteString("    sibling_test.go:1: older sibling diagnostic\n")
	log.WriteString("--- PASS: TestParent/sibling (0.00s)\n")
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString(childDiagnostic + "\n")
	for i := 1; i < surveyContextBefore; i++ {
		fmt.Fprintf(&log, "    diff line %d\n", i)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/child (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if strings.Contains(got, "older sibling diagnostic") {
		t.Fatalf("older sibling diagnostic was substituted into the ordinary tail: %q", got)
	}
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("failed-child diagnostic was omitted from the ordinary tail: %q", got)
	}
	for i := 1; i < surveyContextBefore; i++ {
		line := fmt.Sprintf("diff line %d", i)
		if !strings.Contains(got, line) {
			t.Fatalf("ordinary child diff line %q was omitted from the full tail: %q", line, got)
		}
	}
}

func TestReplaySurveyFailuresKeepsFullOrdinaryTailWithoutFailedChildDiagnostic(t *testing.T) {
	const parentDiagnostic = "    parent_test.go:10: parent assertion"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestParent/sibling\n")
	log.WriteString("    sibling_test.go:1: older sibling diagnostic\n")
	log.WriteString("--- PASS: TestParent/sibling (0.00s)\n")
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString("--- PASS: TestParent/child (0.00s)\n")
	log.WriteString(parentDiagnostic + "\n")
	for i := 1; i < surveyContextBefore; i++ {
		fmt.Fprintf(&log, "    output line %d\n", i)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if strings.Contains(got, "older sibling diagnostic") {
		t.Fatalf("older sibling diagnostic was substituted into the ordinary tail: %q", got)
	}
	if !strings.Contains(got, parentDiagnostic) {
		t.Fatalf("parent diagnostic was omitted from the ordinary tail: %q", got)
	}
	for i := 1; i < surveyContextBefore; i++ {
		line := fmt.Sprintf("output line %d", i)
		if !strings.Contains(got, line) {
			t.Fatalf("ordinary parent output line %q was omitted from the full tail: %q", line, got)
		}
	}
}

func TestReplaySurveyFailuresFindsFailedChildBeyondAfterWindow(t *testing.T) {
	const childDiagnostic = "    child_test.go:5: child failure"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestParent/child1\n")
	log.WriteString(childDiagnostic + "\n")
	log.WriteString("=== RUN   TestParent/child2\n")
	log.WriteString("    child_test.go:9: passing child log\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	for i := 2; i <= surveyContextAfter+1; i++ {
		fmt.Fprintf(&log, "    --- PASS: TestParent/child%d (0.00s)\n", i)
	}
	log.WriteString("    --- FAIL: TestParent/child1 (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("failed child diagnostic beyond after-context was omitted: %q", got)
	}
}

// TestReplaySurveyFailuresPrioritizesChildDiagnosticOverSiblingDirectOutput
// keeps an owned child diagnostic ahead of unindented output after a sibling
// NAME frame, which cannot be attributed to either test.
func TestReplaySurveyFailuresPrioritizesChildDiagnosticOverSiblingDirectOutput(t *testing.T) {
	const childDiagnostic = "    child_test.go:5: child failure"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString(childDiagnostic + "\n")
	log.WriteString("=== NAME  TestSibling\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "sibling direct output line %d\n", i+1)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("child diagnostic was omitted ahead of sibling direct output: %q", got)
	}
}

// TestReplaySurveyFailuresFallsBackWhenOnlySiblingOutputIsSelected covers
// indented sibling output between a sibling NAME frame and the parent's
// verdict. It cannot be expanded as owned context, so the ordinary block must
// be retained instead of being replaced by a marker-only excerpt.
func TestReplaySurveyFailuresFallsBackWhenOnlySiblingOutputIsSelected(t *testing.T) {
	const output = "    sibling_test.go:1: sibling output"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== NAME  TestSibling\n")
	log.WriteString(output + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, output) {
		t.Fatalf("sibling-owned ordinary output was dropped from fallback replay: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsParentAssertionAheadOfLongSiblingTail covers
// non-diagnostic sibling output after NAME. A full ordinary tail must not
// consume the expansion budget before the parent's source diagnostic is
// selected.
func TestReplaySurveyFailuresKeepsParentAssertionAheadOfLongSiblingTail(t *testing.T) {
	const assertion = "    parent_test.go:101: parent assertion before sibling tail"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== CONT  TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== NAME  TestSibling\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "    sibling output line %d\n", i+1)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was omitted ahead of a long sibling tail: %q", got)
	}
}

// TestReplaySurveyFailuresExpandsPastMismatchedNameBoundary covers a parent
// failure with no sibling verdict before it: the sibling's NAME frame is the
// nearest framework boundary, so ordinary framing would omit the parent's
// earlier assertion instead of invoking the owner-aware expansion.
func TestReplaySurveyFailuresExpandsPastMismatchedNameBoundary(t *testing.T) {
	const assertion = "    parent_test.go:101: parent assertion before sibling output"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== CONT  TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== NAME  TestSibling\n")
	log.WriteString("    sibling_test.go:1: sibling diagnostic\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was omitted across mismatched NAME boundary: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsNestedMultilineContinuation covers a parent
// with many earlier subtest diagnostics followed by a failing last subtest's
// non-diagnostic multiline output. The nested owner is still part of the
// failing parent, so expansion must not replace that continuation with the
// earlier diagnostics.
func TestReplaySurveyFailuresKeepsNestedMultilineContinuation(t *testing.T) {
	const continuation = "        - last subtest diff continuation line 2"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== RUN   TestParent/earlier\n")
	for i := range surveyContextBefore + 1 {
		fmt.Fprintf(&log, "    earlier_test.go:%d: earlier diagnostic\n", i+1)
	}
	log.WriteString("=== RUN   TestParent/last\n")
	log.WriteString("        - last subtest diff line 1\n")
	log.WriteString(continuation + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, continuation) {
		t.Fatalf("nested multiline continuation was replaced by earlier diagnostics: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsNestedMultilineContinuationWithParentDiagnostic
// covers the same tail when expansion also finds one parent-owned diagnostic.
// The ordinary tail must win over older source diagnostics so a failing
// subtest's multiline diff remains readable.
func TestReplaySurveyFailuresKeepsNestedMultilineContinuationWithParentDiagnostic(t *testing.T) {
	const continuation = "        - last subtest diff continuation line 2"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("    parent_test.go:1: parent diagnostic\n")
	log.WriteString("=== RUN   TestParent/earlier\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "    earlier_test.go:%d: earlier diagnostic\n", i+1)
	}
	log.WriteString("=== RUN   TestParent/last\n")
	log.WriteString("        - last subtest diff line 1\n")
	log.WriteString(continuation + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/last (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, continuation) {
		t.Fatalf("nested multiline continuation was replaced by parent diagnostics: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsFailingChildDiagnosticAfterParentSetup covers
// parent setup logs that fill the diagnostic budget before a child fails. The
// child's source diagnostic must survive because it belongs to the ordinary
// tail and to the failing test's descendant.
func TestReplaySurveyFailuresKeepsFailingChildDiagnosticAfterParentSetup(t *testing.T) {
	const boom = "    child_test.go:5: boom"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString("=== CONT  TestParent\n")
	for i := range surveyContextBefore + 1 {
		fmt.Fprintf(&log, "    setup_test.go:%d: parent setup diagnostic\n", i+1)
	}
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString(boom + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/child (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, boom) {
		t.Fatalf("failing child diagnostic was omitted after parent setup logs: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsNewestOwnedTail pins the bounded overflow rule
// for ordinary descendant output: the newest lines survive around the
// reserved parent assertion as one contiguous tail.
func TestReplaySurveyFailuresKeepsNewestOwnedTail(t *testing.T) {
	const assertion = "    parent_test.go:101: parent assertion before child output"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== RUN   TestParent/child\n")
	for i := range surveyContextBefore {
		fmt.Fprintf(&log, "        child output line %d\n", i+1)
	}
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was omitted: %q", got)
	}
	if strings.Contains(got, "        child output line 1\n") {
		t.Fatalf("oldest owned line was retained instead of dropping the oldest: %q", got)
	}
	for i := 2; i <= surveyContextBefore; i++ {
		line := fmt.Sprintf("        child output line %d", i)
		if !strings.Contains(got, line) {
			t.Fatalf("contiguous newest owned tail line %d was omitted: %q", i, got)
		}
	}
}

// TestReplaySurveyFailuresExpandsChildDiagnosticWithEmptyWindow covers a
// mismatched NAME owner whose verdict leaves no ordinary context before the
// parent marker. Expansion must still surface the failing child's diagnostic.
func TestReplaySurveyFailuresExpandsChildDiagnosticWithEmptyWindow(t *testing.T) {
	const diagnostic = "    child_test.go:7: boom"
	path := writeSurveyLog(t,
		"=== RUN   TestParent\n"+
			"=== CONT  TestParent\n"+
			"=== RUN   TestParent/child\n"+
			diagnostic+"\n"+
			"=== NAME  TestSibling\n"+
			"--- PASS: TestSibling (0.00s)\n"+
			"--- FAIL: TestParent (0.00s)\n"+
			"    --- FAIL: TestParent/child (0.00s)\n")

	got := strings.Join(replayLines(t, path, 10), "\n")
	if !strings.Contains(got, diagnostic) {
		t.Fatalf("child diagnostic was omitted from empty-window expansion: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsChildDiagnosticAfterVerboseParentSetup covers
// an ordinary window with no lines owned by the failing test or descendant,
// where a sibling verdict sits immediately before the parent failure. The
// child's diagnostic must outrank older parent setup.
func TestReplaySurveyFailuresKeepsChildDiagnosticAfterVerboseParentSetup(t *testing.T) {
	const childDiagnostic = "    child_test.go:5: child failure"
	const newestParentSetup = "    setup_test.go:11: parent setup diagnostic"
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	for i := range surveyContextBefore + 1 {
		fmt.Fprintf(&log, "    setup_test.go:%d: parent setup diagnostic\n", i+1)
	}
	log.WriteString("=== RUN   TestParent/child\n")
	log.WriteString(childDiagnostic + "\n")
	log.WriteString("=== RUN   TestSibling\n")
	log.WriteString("--- PASS: TestSibling (0.00s)\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")
	log.WriteString("    --- FAIL: TestParent/child (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, childDiagnostic) {
		t.Fatalf("child diagnostic was omitted after verbose parent setup: %q", got)
	}
	if !strings.Contains(got, newestParentSetup) {
		t.Fatalf("newest parent setup diagnostic was omitted: %q", got)
	}
}

func TestSurveyFailureNameIgnoresPanicMarker(t *testing.T) {
	if got := surveyFailureName("panic: child process died"); got != "" {
		t.Fatalf("panic marker got failure name %q, want empty", got)
	}
}

// TestReplaySurveyFailuresHandlesBufferedNestedVerdicts is a source-order
// smoke/contract test for the Go 1.27 flushToParent shape: a sibling's
// top-level PASS precedes its indented nested verdicts, then the parent's
// unframed output precedes its FAIL. It intentionally is not a discriminator
// for the rejected nested-owner parser; it asserts that the parent's
// assertion and output survive this buffered source order.
func TestReplaySurveyFailuresHandlesBufferedNestedVerdicts(t *testing.T) {
	const (
		assertion = "    parent_test.go:110: parent assertion before sibling output"
		parentLog = "parent buffered output after sibling verdicts"
	)
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== RUN   TestSibling\n")
	log.WriteString("--- PASS: TestSibling (0.00s)\n")
	log.WriteString("    --- PASS: TestSibling/sub (0.00s)\n")
	log.WriteString("    --- PASS: TestSibling/sub2 (0.00s)\n")
	log.WriteString(parentLog + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) {
		t.Fatalf("parent assertion was omitted after buffered nested verdicts: %q", got)
	}
	if !strings.Contains(got, parentLog) {
		t.Fatalf("parent output lost ownership after buffered nested verdicts: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsUnindentedFailureOutput is the D1 contract: a
// failing test's unindented direct output (fmt.Println, log.Print, a child
// process) sits with its verdict, and the excerpt must carry it. The framework
// frames those lines with unindented output of its own, so a block runs from
// the previous framework line to the next one rather than stopping at the
// first line that is not indented.
func TestReplaySurveyFailuresKeepsUnindentedFailureOutput(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestPrints\n"+
			"WORKER: building cache index\n"+
			"2026/09/21 21:28:27 worker: connecting to peer\n"+
			"    thing_test.go:12: a framed log line\n"+
			"    thing_test.go:13: the fatal message\n"+
			"--- FAIL: TestPrints (0.00s)\n"+
			"=== RUN   TestNext\n")
	want := []string{
		"WORKER: building cache index",
		"2026/09/21 21:28:27 worker: connecting to peer",
		"    thing_test.go:12: a framed log line",
		"    thing_test.go:13: the fatal message",
		"--- FAIL: TestPrints (0.00s)",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("replayed %q, want the failure's own unindented output carried %q", got, want)
	}

	// The before bound still holds: a failure with more output ahead than a
	// block keeps shows only the last surveyContextBefore lines of it, and the
	// green test's own run line ends the block above.
	var noisy strings.Builder
	noisy.WriteString("=== RUN   TestNoisy\n")
	for i := range surveyContextBefore + surveyContextAfter {
		_, _ = fmt.Fprintf(&noisy, "WORKER: output line %d\n", i)
	}
	noisy.WriteString("--- FAIL: TestNoisy (0.00s)\n")
	got := replayLines(t, writeSurveyLog(t, noisy.String()), 10)
	if len(got) != surveyContextBefore+1 {
		t.Fatalf("replayed %d lines of a noisy failure, want %d:\n%s",
			len(got), surveyContextBefore+1, strings.Join(got, "\n"))
	}
	if wantFirst := fmt.Sprintf("WORKER: output line %d", surveyContextAfter); got[0] != wantFirst {
		t.Fatalf("excerpt starts at %q, want %q: the before bound keeps the %d output lines nearest the verdict", got[0], wantFirst, surveyContextBefore)
	}
}

// TestReplaySurveyFailuresKeepsUnindentedOutputAfterSiblingName covers direct
// output after a sibling NAME frame when the parent already has an assertion.
// The output is unindented, so it cannot be distinguished from the parent's
// direct output and must remain in the bounded excerpt.
func TestReplaySurveyFailuresKeepsUnindentedOutputAfterSiblingName(t *testing.T) {
	const (
		assertion = "    parent_test.go:42: parent assertion"
		output    = "parent child-process stderr"
	)
	var log strings.Builder
	log.WriteString("=== RUN   TestParent\n")
	log.WriteString(assertion + "\n")
	log.WriteString("=== NAME  TestSibling\n")
	log.WriteString("    sibling_test.go:1: sibling log\n")
	log.WriteString(output + "\n")
	log.WriteString("--- FAIL: TestParent (0.00s)\n")

	got := strings.Join(replayLines(t, writeSurveyLog(t, log.String()), 10), "\n")
	if !strings.Contains(got, assertion) || !strings.Contains(got, output) {
		t.Fatalf("parent assertion or direct output was omitted after sibling NAME: %q", got)
	}
}

// TestReplaySurveyFailuresKeepsVerdictLikeTestOutput is the review finding on
// the D1 fix: the boundary predicate matched `FAIL`, `PASS`, and `ok` by
// prefix, so a failing test's own `FAIL: ...`, `PASS: ...`, `FAILURE: ...`,
// `ok done`, or `PASSWORD=...` line was read as toolchain framing and became a
// boundary that cut the diagnosis out of the excerpt it exists to show. Only
// the toolchain's exact verdict forms may end a block.
func TestReplaySurveyFailuresKeepsVerdictLikeTestOutput(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestLooksRed\n"+
			"FAIL: fixture-gamma is green and only looks red\n"+
			"ok done\n"+
			"--- FAIL: TestLooksRed (0.00s)\n"+
			"PASS: peer up\n"+
			"FAILURE: cannot connect\n"+
			"PASSWORD=hunter2\n"+
			"=== RUN   TestNext\n")
	want := []string{
		"FAIL: fixture-gamma is green and only looks red",
		"ok done",
		"--- FAIL: TestLooksRed (0.00s)",
		"PASS: peer up",
		"FAILURE: cannot connect",
		"PASSWORD=hunter2",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("a failing test's verdict-like output ended the block: replayed %q, want %q", got, want)
	}
}

// TestReplaySurveyFailuresVerdictFormsStillBound pins the other side of the
// same predicate: the toolchain's exact verdict forms still end a block. A
// test's own `ok done` is output, while `go test`'s summary `ok  \tpkg` is
// framing; the binary's bare `PASS` and the package verdict `FAIL\tpkg` follow
// suit. Under the old prefix match the first block ended at the `ok done` line,
// so this case was red too.
func TestReplaySurveyFailuresVerdictFormsStillBound(t *testing.T) {
	path := writeSurveyLog(t,
		"--- FAIL: TestFirst (0.00s)\n"+
			"ok done\n"+
			"ok  \tpkg\t0.01s\n"+
			"--- FAIL: TestSecond (0.00s)\n"+
			"    thing_test.go:1: the second failure\n"+
			"PASS\n"+
			"FAIL\tpkg\t0.01s\n")
	want := []string{
		"--- FAIL: TestFirst (0.00s)",
		"ok done",
		"--- FAIL: TestSecond (0.00s)",
		"    thing_test.go:1: the second failure",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("the toolchain's exact verdict forms no longer bound a block: replayed %q, want %q", got, want)
	}
}

// TestReplaySurveyFailuresKeepsFramingLookalikes is the follow-up review
// finding: the boundary predicate matched `=== `, `--- `, and the verdict
// tokens by prefix, so a failing test's own unindented output shaped like the
// framing — a printed diff's `--- expected`, or a line that merely begins with
// `--- FAILURE:`, `FAIL `, `PASS `, or `ok  ` — was read as toolchain framing
// (or, for `--- FAILURE:`, as a failure marker) and cut the diagnosis out of
// the excerpt it exists to show. Only the toolchain's actual framing grammar
// may end a block or announce a failure, and every line here stays.
func TestReplaySurveyFailuresKeepsFramingLookalikes(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestLooksFramed\n"+
			"--- expected\n"+
			"--- FAILURE: not really a verdict\n"+
			"FAIL reason\n"+
			"PASS details\n"+
			"ok  details\n"+
			"--- FAIL: TestLooksFramed (0.00s)\n")
	want := []string{
		"--- expected",
		"--- FAILURE: not really a verdict",
		"FAIL reason",
		"PASS details",
		"ok  details",
		"--- FAIL: TestLooksFramed (0.00s)",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("a failing test's framing-shaped output ended the block: replayed %q, want %q", got, want)
	}
}

// TestReplaySurveyFailuresMarkerlessTailWithTestOKPrint is the D2 contract:
// the excerpt runs only once the survey pass has already exited nonzero, so
// there is no green verdict to consult. A log with no failure marker whose
// last line is the failing test's own unindented `ok done` print — which the
// removed green-verdict check read as the toolchain's `ok  pkg` and suppressed
// the fallback for — must still print its bounded tail.
func TestReplaySurveyFailuresMarkerlessTailWithTestOKPrint(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestDies\n"+
			"worker: about to die\n"+
			"ok done\n")
	want := []string{
		"=== RUN   TestDies",
		"worker: about to die",
		"ok done",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("a markerless red log ending in a test's own %q replayed %q, want its bounded tail %q", "ok done", got, want)
	}
}

// TestReplaySurveyFailuresMarkerlessFailureShowsTail covers the red log with no
// marker at all: a survey that dies with a fatal error, an os.Exit, or a kill
// leaves no `--- FAIL`/`panic:` block behind, and the excerpt must not be left
// empty. A bounded tail of the log stands in.
func TestReplaySurveyFailuresMarkerlessFailureShowsTail(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestExits\n"+
			"dying hard, with no verdict and no marker\n")
	want := []string{
		"=== RUN   TestExits",
		"dying hard, with no verdict and no marker",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("a markerless red log replayed %q, want its bounded tail %q", got, want)
	}

	// The tail is bounded like a block: a crash dump must not carry its whole
	// stack into the summary. The excerpt keeps the last surveyTailLines lines.
	var crash strings.Builder
	crash.WriteString("=== RUN   TestCrashes\n")
	for i := range surveyTailLines + surveyContextAfter {
		_, _ = fmt.Fprintf(&crash, "    crash frame %d\n", i)
	}
	got := replayLines(t, writeSurveyLog(t, crash.String()), 10)
	if len(got) != surveyTailLines {
		t.Fatalf("a markerless crash replayed %d lines, want the bounded tail of %d:\n%s",
			len(got), surveyTailLines, strings.Join(got, "\n"))
	}
	if wantFirst := fmt.Sprintf("    crash frame %d", surveyContextAfter); got[0] != wantFirst {
		t.Fatalf("tail starts at %q, want %q: the excerpt is the END of the log", got[0], wantFirst)
	}
}

// TestReplaySurveyFailuresAdjacentFailuresDoNotOverlap pins block boundaries:
// two failures close enough that their context windows would overlap print each
// line once, not twice.
func TestReplaySurveyFailuresAdjacentFailuresDoNotOverlap(t *testing.T) {
	path := writeSurveyLog(t,
		"--- FAIL: TestFirst (0.00s)\n"+
			"    thing_test.go:1: first assertion\n"+
			"--- FAIL: TestSecond (0.00s)\n"+
			"    thing_test.go:2: second assertion\n")
	want := []string{
		"--- FAIL: TestFirst (0.00s)",
		"    thing_test.go:1: first assertion",
		"--- FAIL: TestSecond (0.00s)",
		"    thing_test.go:2: second assertion",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("adjacent failures replayed %q, want each line once %q", got, want)
	}
}

// TestReplaySurveyFailuresShowsPanic covers the other marker: `panic:` is a
// framework line too, so the failing test's verdict block ends at the panic
// line and the panic's own block carries its message plus the stack head, up
// to the after bound.
func TestReplaySurveyFailuresShowsPanic(t *testing.T) {
	path := writeSurveyLog(t,
		"=== RUN   TestPanics\n"+
			"--- FAIL: TestPanics (0.00s)\n"+
			"panic: boom as instructed\n"+
			"\n"+
			"goroutine 1 [running]:\n"+
			"\tpkg.TestPanics(0x0)\n"+
			"\t\tthing_test.go:21 +0x25\n")
	want := []string{
		"--- FAIL: TestPanics (0.00s)",
		"panic: boom as instructed",
		"",
		"goroutine 1 [running]:",
		"\tpkg.TestPanics(0x0)",
		"\t\tthing_test.go:21 +0x25",
	}
	if got := replayLines(t, path, 10); !slices.Equal(got, want) {
		t.Fatalf("replayed %q, want %q", got, want)
	}
}

// TestReplaySurveyFailuresBoundsOutput pins the two bounds. A failing test
// that logs without limit must not carry its whole log into the worktree's
// summary, and a suite with many failures must not either: the excerpt is a
// failure block, not the suite log it is an excerpt of.
func TestReplaySurveyFailuresBoundsOutput(t *testing.T) {
	// More output ahead of the marker than a block keeps: the block starts
	// surveyContextBefore lines above the verdict, dropping the
	// surveyContextAfter lines that sit ahead of those.
	var spam strings.Builder
	spam.WriteString("=== RUN   TestSpam\n")
	for i := range surveyContextBefore + surveyContextAfter {
		_, _ = fmt.Fprintf(&spam, "    thing_test.go:%d: line %d\n", i, i)
	}
	spam.WriteString("--- FAIL: TestSpam (0.00s)\n")
	got := replayLines(t, writeSurveyLog(t, spam.String()), 10)
	if len(got) != surveyContextBefore+1 {
		t.Fatalf("replayed %d lines of a noisy failure, want %d:\n%s",
			len(got), surveyContextBefore+1, strings.Join(got, "\n"))
	}
	wantFirst := fmt.Sprintf("    thing_test.go:%d: line %d", surveyContextAfter, surveyContextAfter)
	if got[0] != wantFirst {
		t.Fatalf("excerpt starts at %q, want the last %d output lines (%q)", got[0], surveyContextBefore, wantFirst)
	}

	// The block count, and not the suite, is the other bound.
	got = replayLines(t, writeSurveyLog(t, "--- FAIL: TestA\n--- FAIL: TestB\n--- FAIL: TestC\n"), 2)
	if len(got) != 2 {
		t.Fatalf("replaySurveyFailures with 2 blocks wrote %d lines, want 2", len(got))
	}
}

// numberedLines formats consecutive lines from first through last with one
// integer argument.
func numberedLines(first, last int, format string) string {
	var sb strings.Builder
	for i := first; i <= last; i++ {
		fmt.Fprintf(&sb, format, i)
	}
	return sb.String()
}

// parentAssertionSubtestsLog builds a parent assertion followed by a subtest's
// diagnostics and both verdicts.
func parentAssertionSubtestsLog(name, assertion string) string {
	return "=== RUN   " + name + "\n" +
		assertion + "\n" +
		"=== RUN   " + name + "/subtest\n" +
		numberedLines(1, surveyContextBefore+1, "    subtest_test.go:%d: subtest diagnostic\n") +
		"--- FAIL: " + name + " (0.00s)\n" +
		"    --- FAIL: " + name + "/subtest (0.00s)\n"
}

// runningTestsSurveyLog builds a timeout log whose panic lists more running
// tests than an ordinary block's after-context holds.
func runningTestsSurveyLog() string {
	var sb strings.Builder
	sb.WriteString("=== RUN   TestEarlier\n--- PASS: TestEarlier (0.00s)\n")
	sb.WriteString("panic: test timed out after 10m0s\n\trunning tests:\n")
	for i := range surveyContextAfter + 4 {
		fmt.Fprintf(&sb, "\t\tTestRunning%02d (10m0s)\n", i)
	}
	sb.WriteString("\ngoroutine 1 [running]:\ntesting.(*M).startAlarm.func1()\n\t/go/src/testing/testing.go:2959 +0x1\n")
	return sb.String()
}

type replaySurveyFailureCase struct {
	name        string
	log         string
	missingFile bool
	blocks      int
	want        []string
	has         []string
	lacks       []string
	once        []string
	check       func(t *testing.T, got []string)
}

// TestReplaySurveyFailuresTable replays each survey failure log shape and
// checks its excerpt, bounds and markerless tail fallback.
func TestReplaySurveyFailuresTable(t *testing.T) {
	tests := []replaySurveyFailureCase{
		{
			name:        "missing file writes nothing",
			missingFile: true,
			blocks:      10,
			check: func(t *testing.T, got []string) {
				if got != nil {
					t.Fatalf("a missing survey log should write nothing, got %q", got)
				}
			},
		},
		{
			name: "shows assertion context",
			log: "=== RUN   TestWrong\n" +
				"    thing_test.go:9: first line of the failure\n" +
				"    thing_test.go:10: the assertion that matters\n" +
				"--- FAIL: TestWrong (0.01s)\n" +
				"    --- FAIL: TestWrong/sub (0.01s)\n" +
				"=== RUN   TestGreen\n" +
				"    thing_test.go:30: green noise\n" +
				"--- PASS: TestGreen (0.00s)\n" +
				"ok  \tpkg\t0.01s\n",
			blocks: 10,
			want: []string{
				"    thing_test.go:9: first line of the failure",
				"    thing_test.go:10: the assertion that matters",
				"--- FAIL: TestWrong (0.01s)",
				"    --- FAIL: TestWrong/sub (0.01s)",
			},
		},
		{
			name: "parent assertion through subtests: retirement settle",
			log: parentAssertionSubtestsLog(
				"TestRetirementTreeSettleDrainsPendingRootAttention",
				"    retirement_test.go:42: pending root attention was not drained",
			),
			blocks: 10,
			check: func(t *testing.T, got []string) {
				joined := strings.Join(got, "\n")
				if !strings.Contains(joined, "    retirement_test.go:42: pending root attention was not drained") {
					t.Errorf("TestRetirementTreeSettleDrainsPendingRootAttention parent assertion was omitted from replay: %q", joined)
				}
				if len(got) > surveyContextBefore+2 {
					t.Errorf("TestRetirementTreeSettleDrainsPendingRootAttention replayed %d lines, want at most %d", len(got), surveyContextBefore+2)
				}
			},
		},
		{
			name: "parent assertion through subtests: retirement delegate",
			log: parentAssertionSubtestsLog(
				"TestRetirementDelegateIdleEntrypointsClaimFirst",
				"    retirement_test.go:84: first idle entrypoint did not claim",
			),
			blocks: 10,
			check: func(t *testing.T, got []string) {
				joined := strings.Join(got, "\n")
				if !strings.Contains(joined, "    retirement_test.go:84: first idle entrypoint did not claim") {
					t.Errorf("TestRetirementDelegateIdleEntrypointsClaimFirst parent assertion was omitted from replay: %q", joined)
				}
				if len(got) > surveyContextBefore+2 {
					t.Errorf("TestRetirementDelegateIdleEntrypointsClaimFirst replayed %d lines, want at most %d", len(got), surveyContextBefore+2)
				}
			},
		},
		{
			name: "expanded block keeps after context",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:42: parent assertion\n" +
				"=== RUN   TestParent/subtest\n" +
				"--- PASS: TestParent/subtest (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/subtest (0.00s)\n" +
				"        child_test.go:9: nested assertion\n" +
				"=== RUN   TestNext\n",
			blocks: 10,
			want: []string{
				"    parent_test.go:42: parent assertion",
				"--- FAIL: TestParent (0.00s)",
				"    --- FAIL: TestParent/subtest (0.00s)",
				"        child_test.go:9: nested assertion",
			},
		},
		{
			name:   "timeout keeps every running test",
			log:    runningTestsSurveyLog(),
			blocks: 10,
			has: []string{
				"TestRunning00", "TestRunning01", "TestRunning02", "TestRunning03", "TestRunning04",
				"TestRunning05", "TestRunning06", "TestRunning07", "TestRunning08", "TestRunning09",
			},
		},
		{
			name: "prefers late parent assertion",
			log: "=== RUN   TestParent\n" +
				numberedLines(1, surveyContextBefore, "    child_test.go:%d: earlier diagnostic\n") +
				"    parent_test.go:99: late parent assertion\n" +
				"=== RUN   TestParallelSibling\n" +
				"--- PASS: TestParallelSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:99: late parent assertion"},
		},
		{
			name: "keeps parent assertion ahead of nested diagnostics",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:99: parent assertion before nested output\n" +
				"=== RUN   TestParent/subtest\n" +
				numberedLines(1, surveyContextBefore, "    nested_test.go:%d: nested diagnostic\n") +
				"--- PASS: TestParent/subtest (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:99: parent assertion before nested output"},
		},
		{
			name: "expands after earlier failure block",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:99: parent assertion before sibling failure\n" +
				"=== RUN   TestSibling\n" +
				"    sibling_test.go:1: sibling output\n" +
				"--- FAIL: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:99: parent assertion before sibling failure"},
		},
		{
			name: "does not repeat earlier expanded context",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== NAME  TestParent\n" +
				"    parent_test.go:99: parent assertion before sibling failure\n" +
				"--- FAIL: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			once:   []string{"    parent_test.go:99: parent assertion before sibling failure"},
			want: []string{
				"--- FAIL: TestSibling (0.00s)",
				"    parent_test.go:99: parent assertion before sibling failure",
				"--- FAIL: TestParent (0.00s)",
			},
		},
		{
			name: "fallback context at block limit",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== NAME  TestParent\n" +
				"    parent_test.go:5: parent assertion at block limit\n" +
				"--- FAIL: TestSibling (0.00s)\n" +
				"=== NAME  TestParent\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 1,
			once:   []string{"    parent_test.go:5: parent assertion at block limit"},
		},
		{
			name: "keeps deferred lines and later assertion",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== NAME  TestParent\n" +
				numberedLines(1, surveyContextBefore, "    parent output line %d\n") +
				"--- FAIL: TestSibling (0.00s)\n" +
				"=== NAME  TestParent\n" +
				"    parent_test.go:99: real assertion\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			once: []string{
				"    parent_test.go:99: real assertion",
				"    parent output line 1",
				"    parent output line 2",
				"    parent output line 3",
				"    parent output line 4",
				"    parent output line 5",
				"    parent output line 6",
				"    parent output line 7",
				"    parent output line 8",
				"    parent output line 9",
				"    parent output line 10",
			},
		},
		{
			name: "defers failed child diagnostic to parent",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== NAME  TestParent/child\n" +
				"    child_test.go:7: failed child assertion\n" +
				"--- FAIL: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			want: []string{
				"--- FAIL: TestSibling (0.00s)",
				"    child_test.go:7: failed child assertion",
				"--- FAIL: TestParent (0.00s)",
			},
		},
		{
			name: "keeps child diagnostic before repeated parent run",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== NAME  TestParent/child\n" +
				"    child_test.go:7: failed child assertion\n" +
				"--- FAIL: TestSibling (0.00s)\n" +
				"=== RUN   TestParent\n" +
				"=== NAME  TestParent\n" +
				"    parent_test.go:8: later parent output\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			want: []string{
				"    child_test.go:7: failed child assertion",
				"--- FAIL: TestSibling (0.00s)",
				"    parent_test.go:8: later parent output",
				"--- FAIL: TestParent (0.00s)",
			},
		},
		{
			name: "keeps unselected sibling context",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== NAME  TestParent\n" +
				"    parent_test.go:1: parent assertion A\n" +
				"=== NAME  TestSibling\n" +
				"    sibling_test.go:2: sibling assertion S\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"=== NAME  TestSibling\n" +
				"    sibling_test.go:3: sibling assertion T\n" +
				"--- FAIL: TestSibling (0.00s)\n",
			blocks: 10,
			once:   []string{"    sibling_test.go:2: sibling assertion S"},
		},
		{
			name: "separates interleaved sibling diagnostics",
			log: "=== RUN   TestParent\n" +
				"=== PAUSE TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== PAUSE TestSibling\n" +
				"=== CONT  TestParent\n" +
				"    parent_test.go:99: parent assertion before sibling output\n" +
				"=== CONT  TestSibling\n" +
				numberedLines(1, surveyContextBefore, "    sibling_test.go:%d: sibling diagnostic\n") +
				"--- PASS: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:99: parent assertion before sibling output"},
		},
		{
			name: "uses NAME frame for sibling ownership",
			log: "=== RUN   TestParent\n" +
				"=== PAUSE TestParent\n" +
				"=== RUN   TestSibling\n" +
				"=== PAUSE TestSibling\n" +
				"=== CONT  TestParent\n" +
				"=== CONT  TestSibling\n" +
				"    sibling_test.go:1: first sibling diagnostic\n" +
				"=== NAME  TestParent\n" +
				"    parent_test.go:99: parent assertion after NAME\n" +
				"=== NAME  TestSibling\n" +
				numberedLines(2, surveyContextBefore+2, "    sibling_test.go:%d: later sibling diagnostic\n") +
				"--- PASS: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:99: parent assertion after NAME"},
			lacks: []string{
				"    sibling_test.go:1: first sibling diagnostic",
				"later sibling diagnostic",
			},
		},
		{
			name: "keeps child diagnostic across sibling NAME",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:5: child failure\n" +
				"=== NAME  TestSibling\n" +
				"    sibling_test.go:1: sibling output\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child (0.00s)\n",
			blocks: 10,
			has:    []string{"    child_test.go:5: child failure"},
			lacks:  []string{"    sibling_test.go:1: sibling output"},
		},
		{
			name: "keeps earlier failed child diagnostic",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:3: using fixture x\n" +
				"    parent_test.go:4: using fixture y\n" +
				"=== RUN   TestParent/child1\n" +
				"    child_test.go:5: child failure\n" +
				"=== RUN   TestParent/child2\n" +
				numberedLines(9, surveyContextBefore+8, "    child_test.go:%d: passing child log\n") +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child1 (0.00s)\n" +
				"    --- PASS: TestParent/child2 (0.00s)\n",
			blocks: 10,
			has: []string{
				"    parent_test.go:4: using fixture y",
				"    child_test.go:5: child failure",
			},
		},
		{
			name: "keeps ordinary child diff when reserving diagnostics",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:3: parent assertion\n" +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:10: mismatch (-want +got)\n" +
				numberedLines(1, surveyContextBefore-1, "    diff line %d\n") +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child (0.00s)\n",
			blocks: 10,
			has: []string{
				"    parent_test.go:3: parent assertion",
				"    child_test.go:10: mismatch (-want +got)",
				"diff line 2",
				"diff line 3",
				"diff line 4",
				"diff line 5",
				"diff line 6",
				"diff line 7",
				"diff line 8",
				"diff line 9",
			},
			lacks: []string{"diff line 1"},
		},
		{
			name: "keeps full ordinary tail without parent diagnostic",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestParent/sibling\n" +
				"    sibling_test.go:1: older sibling diagnostic\n" +
				"--- PASS: TestParent/sibling (0.00s)\n" +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:10: mismatch (-want +got)\n" +
				numberedLines(1, surveyContextBefore-1, "    diff line %d\n") +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child (0.00s)\n",
			blocks: 10,
			has: []string{
				"    child_test.go:10: mismatch (-want +got)",
				"diff line 1",
				"diff line 2",
				"diff line 3",
				"diff line 4",
				"diff line 5",
				"diff line 6",
				"diff line 7",
				"diff line 8",
				"diff line 9",
			},
			lacks: []string{"older sibling diagnostic"},
		},
		{
			name: "keeps full ordinary tail without failed child diagnostic",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestParent/sibling\n" +
				"    sibling_test.go:1: older sibling diagnostic\n" +
				"--- PASS: TestParent/sibling (0.00s)\n" +
				"=== RUN   TestParent/child\n" +
				"--- PASS: TestParent/child (0.00s)\n" +
				"    parent_test.go:10: parent assertion\n" +
				numberedLines(1, surveyContextBefore-1, "    output line %d\n") +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has: []string{
				"    parent_test.go:10: parent assertion",
				"output line 1",
				"output line 2",
				"output line 3",
				"output line 4",
				"output line 5",
				"output line 6",
				"output line 7",
				"output line 8",
				"output line 9",
			},
			lacks: []string{"older sibling diagnostic"},
		},
		{
			name: "finds failed child beyond after window",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestParent/child1\n" +
				"    child_test.go:5: child failure\n" +
				"=== RUN   TestParent/child2\n" +
				"    child_test.go:9: passing child log\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				numberedLines(2, surveyContextAfter+1, "    --- PASS: TestParent/child%d (0.00s)\n") +
				"    --- FAIL: TestParent/child1 (0.00s)\n",
			blocks: 10,
			has:    []string{"    child_test.go:5: child failure"},
		},
		{
			name: "prioritizes child diagnostic over sibling direct output",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:5: child failure\n" +
				"=== NAME  TestSibling\n" +
				numberedLines(1, surveyContextBefore, "sibling direct output line %d\n") +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    child_test.go:5: child failure"},
		},
		{
			name: "falls back when only sibling output is selected",
			log: "=== RUN   TestParent\n" +
				"=== NAME  TestSibling\n" +
				"    sibling_test.go:1: sibling output\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    sibling_test.go:1: sibling output"},
		},
		{
			name: "keeps parent assertion ahead of long sibling tail",
			log: "=== RUN   TestParent\n" +
				"=== CONT  TestParent\n" +
				"    parent_test.go:101: parent assertion before sibling tail\n" +
				"=== NAME  TestSibling\n" +
				numberedLines(1, surveyContextBefore, "    sibling output line %d\n") +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:101: parent assertion before sibling tail"},
		},
		{
			name: "expands past mismatched NAME boundary",
			log: "=== RUN   TestParent\n" +
				"=== CONT  TestParent\n" +
				"    parent_test.go:101: parent assertion before sibling output\n" +
				"=== NAME  TestSibling\n" +
				"    sibling_test.go:1: sibling diagnostic\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"    parent_test.go:101: parent assertion before sibling output"},
		},
		{
			name: "keeps nested multiline continuation",
			log: "=== RUN   TestParent\n" +
				"=== RUN   TestParent/earlier\n" +
				numberedLines(1, surveyContextBefore+1, "    earlier_test.go:%d: earlier diagnostic\n") +
				"=== RUN   TestParent/last\n" +
				"        - last subtest diff line 1\n" +
				"        - last subtest diff continuation line 2\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has:    []string{"        - last subtest diff continuation line 2"},
		},
		{
			name: "keeps nested multiline continuation with parent diagnostic",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:1: parent diagnostic\n" +
				"=== RUN   TestParent/earlier\n" +
				numberedLines(1, surveyContextBefore, "    earlier_test.go:%d: earlier diagnostic\n") +
				"=== RUN   TestParent/last\n" +
				"        - last subtest diff line 1\n" +
				"        - last subtest diff continuation line 2\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/last (0.00s)\n",
			blocks: 10,
			has:    []string{"        - last subtest diff continuation line 2"},
		},
		{
			name: "keeps failing child diagnostic after parent setup",
			log: "=== RUN   TestParent\n" +
				"=== CONT  TestParent\n" +
				numberedLines(1, surveyContextBefore+1, "    setup_test.go:%d: parent setup diagnostic\n") +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:5: boom\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child (0.00s)\n",
			blocks: 10,
			has:    []string{"    child_test.go:5: boom"},
		},
		{
			name: "keeps newest owned tail",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:101: parent assertion before child output\n" +
				"=== RUN   TestParent/child\n" +
				numberedLines(1, surveyContextBefore, "        child output line %d\n") +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has: []string{
				"    parent_test.go:101: parent assertion before child output",
				"        child output line 2",
				"        child output line 3",
				"        child output line 4",
				"        child output line 5",
				"        child output line 6",
				"        child output line 7",
				"        child output line 8",
				"        child output line 9",
				"        child output line 10",
			},
			lacks: []string{"        child output line 1\n"},
		},
		{
			name: "expands child diagnostic with empty window",
			log: "=== RUN   TestParent\n" +
				"=== CONT  TestParent\n" +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:7: boom\n" +
				"=== NAME  TestSibling\n" +
				"--- PASS: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child (0.00s)\n",
			blocks: 10,
			has:    []string{"    child_test.go:7: boom"},
		},
		{
			name: "keeps child diagnostic after verbose parent setup",
			log: "=== RUN   TestParent\n" +
				numberedLines(1, surveyContextBefore+1, "    setup_test.go:%d: parent setup diagnostic\n") +
				"=== RUN   TestParent/child\n" +
				"    child_test.go:5: child failure\n" +
				"=== RUN   TestSibling\n" +
				"--- PASS: TestSibling (0.00s)\n" +
				"--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/child (0.00s)\n",
			blocks: 10,
			has: []string{
				"    child_test.go:5: child failure",
				"    setup_test.go:11: parent setup diagnostic",
			},
		},
		{
			name: "handles buffered nested verdicts",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:110: parent assertion before sibling output\n" +
				"=== RUN   TestSibling\n" +
				"--- PASS: TestSibling (0.00s)\n" +
				"    --- PASS: TestSibling/sub (0.00s)\n" +
				"    --- PASS: TestSibling/sub2 (0.00s)\n" +
				"parent buffered output after sibling verdicts\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has: []string{
				"    parent_test.go:110: parent assertion before sibling output",
				"parent buffered output after sibling verdicts",
			},
		},
		{
			name: "keeps unindented failure output",
			log: "=== RUN   TestPrints\n" +
				"WORKER: building cache index\n" +
				"2026/09/21 21:28:27 worker: connecting to peer\n" +
				"    thing_test.go:12: a framed log line\n" +
				"    thing_test.go:13: the fatal message\n" +
				"--- FAIL: TestPrints (0.00s)\n" +
				"=== RUN   TestNext\n",
			blocks: 10,
			want: []string{
				"WORKER: building cache index",
				"2026/09/21 21:28:27 worker: connecting to peer",
				"    thing_test.go:12: a framed log line",
				"    thing_test.go:13: the fatal message",
				"--- FAIL: TestPrints (0.00s)",
			},
		},
		{
			name: "bounds unindented output ahead of verdict",
			log: "=== RUN   TestNoisy\n" +
				numberedLines(0, surveyContextBefore+surveyContextAfter-1, "WORKER: output line %d\n") +
				"--- FAIL: TestNoisy (0.00s)\n",
			blocks: 10,
			check: func(t *testing.T, got []string) {
				if len(got) != surveyContextBefore+1 {
					t.Fatalf("replayed %d lines of a noisy failure, want %d:\n%s",
						len(got), surveyContextBefore+1, strings.Join(got, "\n"))
				}
				if wantFirst := "WORKER: output line 6"; got[0] != wantFirst {
					t.Fatalf("excerpt starts at %q, want %q: the before bound keeps the %d output lines nearest the verdict", got[0], wantFirst, surveyContextBefore)
				}
			},
		},
		{
			name: "keeps unindented output after sibling NAME",
			log: "=== RUN   TestParent\n" +
				"    parent_test.go:42: parent assertion\n" +
				"=== NAME  TestSibling\n" +
				"    sibling_test.go:1: sibling log\n" +
				"parent child-process stderr\n" +
				"--- FAIL: TestParent (0.00s)\n",
			blocks: 10,
			has: []string{
				"    parent_test.go:42: parent assertion",
				"parent child-process stderr",
			},
		},
		{
			name: "keeps verdict-like test output",
			log: "=== RUN   TestLooksRed\n" +
				"FAIL: fixture-gamma is green and only looks red\n" +
				"ok done\n" +
				"--- FAIL: TestLooksRed (0.00s)\n" +
				"PASS: peer up\n" +
				"FAILURE: cannot connect\n" +
				"PASSWORD=hunter2\n" +
				"=== RUN   TestNext\n",
			blocks: 10,
			want: []string{
				"FAIL: fixture-gamma is green and only looks red",
				"ok done",
				"--- FAIL: TestLooksRed (0.00s)",
				"PASS: peer up",
				"FAILURE: cannot connect",
				"PASSWORD=hunter2",
			},
		},
		{
			name: "exact verdict forms still bound",
			log: "--- FAIL: TestFirst (0.00s)\n" +
				"ok done\n" +
				"ok  \tpkg\t0.01s\n" +
				"--- FAIL: TestSecond (0.00s)\n" +
				"    thing_test.go:1: the second failure\n" +
				"PASS\n" +
				"FAIL\tpkg\t0.01s\n",
			blocks: 10,
			want: []string{
				"--- FAIL: TestFirst (0.00s)",
				"ok done",
				"--- FAIL: TestSecond (0.00s)",
				"    thing_test.go:1: the second failure",
			},
		},
		{
			name: "keeps framing lookalikes",
			log: "=== RUN   TestLooksFramed\n" +
				"--- expected\n" +
				"--- FAILURE: not really a verdict\n" +
				"FAIL reason\n" +
				"PASS details\n" +
				"ok  details\n" +
				"--- FAIL: TestLooksFramed (0.00s)\n",
			blocks: 10,
			want: []string{
				"--- expected",
				"--- FAILURE: not really a verdict",
				"FAIL reason",
				"PASS details",
				"ok  details",
				"--- FAIL: TestLooksFramed (0.00s)",
			},
		},
		{
			name: "markerless tail with test ok print",
			log: "=== RUN   TestDies\n" +
				"worker: about to die\n" +
				"ok done\n",
			blocks: 10,
			want: []string{
				"=== RUN   TestDies",
				"worker: about to die",
				"ok done",
			},
		},
		{
			name: "markerless failure shows tail",
			log: "=== RUN   TestExits\n" +
				"dying hard, with no verdict and no marker\n",
			blocks: 10,
			want: []string{
				"=== RUN   TestExits",
				"dying hard, with no verdict and no marker",
			},
		},
		{
			name: "markerless crash tail stays bounded",
			log: "=== RUN   TestCrashes\n" +
				numberedLines(0, surveyTailLines+surveyContextAfter-1, "    crash frame %d\n"),
			blocks: 10,
			check: func(t *testing.T, got []string) {
				if len(got) != surveyTailLines {
					t.Fatalf("a markerless crash replayed %d lines, want the bounded tail of %d:\n%s",
						len(got), surveyTailLines, strings.Join(got, "\n"))
				}
				if wantFirst := "    crash frame 6"; got[0] != wantFirst {
					t.Fatalf("tail starts at %q, want %q: the excerpt is the END of the log", got[0], wantFirst)
				}
			},
		},
		{
			name: "adjacent failures do not overlap",
			log: "--- FAIL: TestFirst (0.00s)\n" +
				"    thing_test.go:1: first assertion\n" +
				"--- FAIL: TestSecond (0.00s)\n" +
				"    thing_test.go:2: second assertion\n",
			blocks: 10,
			want: []string{
				"--- FAIL: TestFirst (0.00s)",
				"    thing_test.go:1: first assertion",
				"--- FAIL: TestSecond (0.00s)",
				"    thing_test.go:2: second assertion",
			},
		},
		{
			name: "shows panic",
			log: "=== RUN   TestPanics\n" +
				"--- FAIL: TestPanics (0.00s)\n" +
				"panic: boom as instructed\n" +
				"\n" +
				"goroutine 1 [running]:\n" +
				"\tpkg.TestPanics(0x0)\n" +
				"\t\tthing_test.go:21 +0x25\n",
			blocks: 10,
			want: []string{
				"--- FAIL: TestPanics (0.00s)",
				"panic: boom as instructed",
				"",
				"goroutine 1 [running]:",
				"\tpkg.TestPanics(0x0)",
				"\t\tthing_test.go:21 +0x25",
			},
		},
		{
			name: "bounds failure output before verdict",
			log: "=== RUN   TestSpam\n" +
				numberedLines(0, surveyContextBefore+surveyContextAfter-1, "    thing_test.go:%[1]d: line %[1]d\n") +
				"--- FAIL: TestSpam (0.00s)\n",
			blocks: 10,
			check: func(t *testing.T, got []string) {
				if len(got) != surveyContextBefore+1 {
					t.Fatalf("replayed %d lines of a noisy failure, want %d:\n%s",
						len(got), surveyContextBefore+1, strings.Join(got, "\n"))
				}
				if wantFirst := "    thing_test.go:6: line 6"; got[0] != wantFirst {
					t.Fatalf("excerpt starts at %q, want the last %d output lines (%q)", got[0], surveyContextBefore, wantFirst)
				}
			},
		},
		{
			name:   "bounds failure block count",
			log:    "--- FAIL: TestA\n--- FAIL: TestB\n--- FAIL: TestC\n",
			blocks: 2,
			check: func(t *testing.T, got []string) {
				if len(got) != 2 {
					t.Fatalf("replaySurveyFailures with 2 blocks wrote %d lines, want 2", len(got))
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nonexistent")
			if !tt.missingFile {
				path = writeSurveyLog(t, tt.log)
			}
			got := replayLines(t, path, tt.blocks)
			for _, line := range tt.once {
				count := 0
				for _, gotLine := range got {
					if gotLine == line {
						count++
					}
				}
				if count != 1 {
					t.Fatalf("line %q occurred %d times, want once: %q", line, count, got)
				}
			}
			if tt.want != nil && !slices.Equal(got, tt.want) {
				t.Fatalf("replayed %q, want %q", got, tt.want)
			}
			joined := strings.Join(got, "\n")
			for _, want := range tt.has {
				if !strings.Contains(joined, want) {
					t.Fatalf("replay omitted %q:\n%s", want, joined)
				}
			}
			for _, lack := range tt.lacks {
				if strings.Contains(joined, lack) {
					t.Fatalf("replay included %q:\n%s", lack, joined)
				}
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func TestEnvPositiveIntTable(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{"empty uses default", "", 7, false},
		{"valid value parsed", "42", 42, false},
		{"non-integer errors", "not-a-number", 0, true},
		{"zero errors", "0", 0, true},
		{"negative errors", "-3", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_POS_INT", tt.value)
			n, err := envPositiveInt("TEST_POS_INT", 7)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("envPositiveInt with %s should error", tt.value)
				}
				return
			}
			if err != nil || n != tt.want {
				t.Fatalf("envPositiveInt(%q) = %d, %v, want %d, nil", tt.value, n, err, tt.want)
			}
		})
	}
}

func TestEnvFlagTable(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  bool
	}{
		{"empty is false", "", false},
		{"zero is false", "0", false},
		{"one is true", "1", true},
		{"anything is true", "anything", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_FLAG", tt.value)
			if got := envFlag("TEST_FLAG"); got != tt.want {
				t.Fatalf("envFlag(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestInterrupterExitCodeTable(t *testing.T) {
	tests := []struct {
		name    string
		signals []syscall.Signal
		want    int
	}{
		{"no signal", nil, 0},
		{"SIGTERM exit code", []syscall.Signal{syscall.SIGTERM}, 143},
		{"SIGINT wins over later SIGTERM", []syscall.Signal{syscall.SIGINT, syscall.SIGTERM}, 130},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := &interrupter{}
			for _, sig := range tt.signals {
				in.interrupt(sig)
			}
			if code := in.exitCode(); code != tt.want {
				t.Fatalf("exitCode = %d, want %d", code, tt.want)
			}
		})
	}
}

func TestFileHasContentTable(t *testing.T) {
	tests := []struct {
		name      string
		emptyPath bool
		missing   bool
		content   string
		want      bool
	}{
		{"empty path", true, false, "", false},
		{"missing file", false, true, "", false},
		{"empty file", false, false, "", false},
		{"non-empty file", false, false, "hello", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := ""
			switch {
			case tt.emptyPath:
			case tt.missing:
				p = filepath.Join(t.TempDir(), "nonexistent")
			default:
				p = filepath.Join(t.TempDir(), "data")
				if err := os.WriteFile(p, []byte(tt.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := fileHasContent(p); got != tt.want {
				t.Fatalf("fileHasContent(%q) = %v, want %v", p, got, tt.want)
			}
		})
	}
}

func TestCopyFileToTable(t *testing.T) {
	tests := []struct {
		name        string
		missing     bool
		content     string
		want        bool
		wantContent string
	}{
		{"missing file", true, "", false, ""},
		{"empty file", false, "", false, ""},
		{"non-empty file", false, "content", true, "content"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "data")
			if tt.missing {
				p = filepath.Join(t.TempDir(), "nonexistent")
			} else if err := os.WriteFile(p, []byte(tt.content), 0o644); err != nil {
				t.Fatal(err)
			}
			var sb strings.Builder
			if got := copyFileTo(&sb, p); got != tt.want {
				t.Fatalf("copyFileTo(%q) = %v, want %v", p, got, tt.want)
			}
			if tt.wantContent != "" && sb.String() != tt.wantContent {
				t.Fatalf("copyFileTo wrote %q, want %q", sb.String(), tt.wantContent)
			}
		})
	}
}

func TestCachedSurveyPathTable(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "explicit cache dir",
			run: func(t *testing.T) {
				cfg := shardsConfig{cacheDir: t.TempDir()}
				got := cfg.cachedSurveyPath("TestA\nTestB\n", parsedFlags{}, "")
				if got == "" {
					t.Fatalf("cachedSurveyPath should not be empty with explicit cacheDir")
				}
				if !strings.HasSuffix(got, ".log") {
					t.Fatalf("cachedSurveyPath should end with .log: %q", got)
				}
			},
		},
		{
			name: "unwritable cache dir falls back to empty",
			run: func(t *testing.T) {
				cfg := shardsConfig{label: "agent", envPrefix: "AGENT", cacheDir: ""}
				tmp := t.TempDir()
				conflict := filepath.Join(tmp, "file")
				if err := os.WriteFile(conflict, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				cfg.cacheDir = filepath.Join(conflict, "sub", "cache")
				got := cfg.cachedSurveyPath("TestA\n", parsedFlags{}, "")
				if got != "" {
					t.Fatalf("cachedSurveyPath with unwritable cacheDir should return empty, got %q", got)
				}
			},
		},
		{
			name: "default GOCACHE",
			run: func(t *testing.T) {
				cfg := shardsConfig{label: "agent", envPrefix: "AGENT", cacheDir: ""}
				gocache, err := exec.Command("go", "env", "GOCACHE").Output()
				if err != nil {
					t.Skipf("go env GOCACHE failed: %v", err)
				}
				if len(strings.TrimSpace(string(gocache))) == 0 {
					t.Skip("GOCACHE is empty")
				}
				got := cfg.cachedSurveyPath("TestA\nTestB\n", parsedFlags{}, "")
				if got == "" {
					t.Fatalf("cachedSurveyPath with default GOCACHE should not be empty")
				}
				if !strings.Contains(got, "evener-agent-shards") {
					t.Fatalf("cachedSurveyPath should contain evener-agent-shards: %q", got)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}
