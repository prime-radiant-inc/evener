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

func TestSurveyFailureNameIgnoresPanicMarker(t *testing.T) {
	if got := surveyFailureName("panic: child process died"); got != "" {
		t.Fatalf("panic marker got failure name %q, want empty", got)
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
