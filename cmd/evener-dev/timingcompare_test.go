package dev

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// runTimingCompareFixture writes the measurement and budget to a fresh
// directory and runs the comparison in process, returning its exit code and
// stdout. The fixture files ARE the comparator's input, so no toolchain runs.
func runTimingCompareFixture(t *testing.T, measured, budget string, args ...string) (int, string) {
	t.Helper()
	return runTimingComparePartsFixture(t, []string{measured}, budget, args...)
}

// runTimingComparePartsFixture compares the rows several runners measured, each
// runner's in a file of its own.
func runTimingComparePartsFixture(t *testing.T, parts []string, budget string, args ...string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	budgetPath := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(budgetPath, []byte(budget), 0o644); err != nil {
		t.Fatal(err)
	}
	args = append([]string{"--budget", budgetPath}, args...)
	for i, rows := range parts {
		path := filepath.Join(dir, fmt.Sprintf("part-%d.tsv", i+1))
		if err := os.WriteFile(path, []byte(rows), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--measured", path)
	}
	var stdout, stderr bytes.Buffer
	code := runTimingCompare(args, &stdout, &stderr)
	if stderr.Len() > 0 {
		t.Logf("stderr:\n%s", stderr.String())
	}
	return code, stdout.String()
}

// TestTimingCompareFailsCPUOverBudget pins the CPU ratio and both exit
// postures: --check --strict fails, while a warn-only --check prints the same
// FAIL verdict and exits 0.
func TestTimingCompareFailsCPUOverBudget(t *testing.T) {
	const measured = "SUM\texample.com/mod\t10.00\nCPU\texample.com/mod\t10.00\n"
	const budget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,"packages":{"example.com/mod":1}}`
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "FAIL  example.com/mod") {
		t.Fatalf("strict check = exit %d:\n%s", code, out)
	}
	code, out = runTimingCompareFixture(t, measured, budget, "--check")
	if code != 0 {
		t.Fatalf("warn-only check = exit %d, want 0:\n%s", code, out)
	}
	if !strings.Contains(out, "FAIL  example.com/mod") || !strings.Contains(out, "warn-only run: would exit non-zero") {
		t.Fatalf("warn-only check did not report the same verdict:\n%s", out)
	}
}

// TestTimingCompareWarnsOnStaleUnitBudgets pins the metric marker: numbers in
// another unit warn, never fail, until a rebaseline rewrites them.
func TestTimingCompareWarnsOnStaleUnitBudgets(t *testing.T) {
	const measured = "SUM\ta\t10.00\nCPU\ta\t5.00\nTEST\ta\tTestX\t0.10\n"
	const budget = `{"metric":"package-wall-seconds","perTestCeilingSeconds":3,"packages":{"a":1}}`
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("a wall-unit budget was enforced against CPU time: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "WARN  a") || !strings.Contains(out, "stale budget") {
		t.Fatalf("the incomparable ratio went unreported:\n%s", out)
	}
}

// TestTimingCompareWallBackstop pins the gross-wait rule: with CPU unchanged,
// 1.8x wall passes as contention and 3x wall fails.
func TestTimingCompareWallBackstop(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,` +
		`"packages":{"a":10,"b":10,"c":10,"d":10,"e":10},` +
		`"wallPackages":{"a":20,"b":20,"c":20,"d":20,"e":20}}`
	run := func(eWall string) string {
		var b strings.Builder
		for _, pkg := range []string{"a", "b", "c", "d"} {
			b.WriteString("SUM\t" + pkg + "\t20.00\nCPU\t" + pkg + "\t10.00\n")
		}
		b.WriteString("SUM\te\t" + eWall + "\nCPU\te\t10.00\n")
		return b.String()
	}
	if code, out := runTimingCompareFixture(t, run("36.00"), budget, "--check", "--strict"); code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("a package at 1.8x wall with unchanged CPU failed: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, run("60.00"), budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL  e") {
		t.Fatalf("a package at 3x wall with unchanged CPU passed: exit %d\n%s", code, out)
	}
}

// TestTimingCompareForgivesUniformSlowdown pins the run-level slowdown: a
// uniformly slow run passes, an outlier on it still fails, and the scaled class
// ceiling still binds beyond the slowdown.
func TestTimingCompareForgivesUniformSlowdown(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,` +
		`"perTestCeiling":{"TestClassed":20},` +
		`"wallPackages":{"a":10,"b":10,"c":10,"d":10,"e":10}}`
	slow := "SUM\ta\t20.00\nSUM\tb\t20.00\nSUM\tc\t20.00\nSUM\td\t21.00\nSUM\te\t20.00\n"
	code, out := runTimingCompareFixture(t, slow+"CPU\ta\t1.00\nTEST\ta\tTestClassed\t39.00\n", budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("a uniformly slow run failed: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "NOTE") {
		t.Fatalf("the slow-runner judgement went unreported:\n%s", out)
	}
	code, out = runTimingCompareFixture(t,
		"SUM\ta\t20.00\nSUM\tb\t20.00\nSUM\tc\t20.00\nSUM\td\t20.00\nSUM\te\t60.00\n", budget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "FAIL  e") {
		t.Fatalf("an outlier passed on a slow runner: exit %d\n%s", code, out)
	}
	code, out = runTimingCompareFixture(t, slow+"CPU\ta\t1.00\nTEST\ta\tTestClassed\t41.00\n", budget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "TestClassed") {
		t.Fatalf("a class breach beyond the scaled ceiling passed: exit %d\n%s", code, out)
	}
}

// measuredCPU is one runner's rows: every package's CPU seconds, multiplied by
// the factor given for it.
func measuredCPU(seconds, factors map[string]float64) string {
	var b strings.Builder
	for _, pkg := range slices.Sorted(maps.Keys(seconds)) {
		factor, ok := factors[pkg]
		if !ok {
			factor = 1
		}
		fmt.Fprintf(&b, "CPU\t%s\t%.2f\n", pkg, seconds[pkg]*factor)
	}
	return b.String()
}

// TestTimingCompareJudgesEachRunnerByItsOwnRows replays two CI runs of the
// tests lane whose packages cost the same and whose runners did not: what a
// package cost is held against the other packages its own runner measured, so a
// slow runner fails nothing and a package that got more expensive fails on
// either runner.
func TestTimingCompareJudgesEachRunnerByItsOwnRows(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"agent":529.74,"agent/doctor":2.7,"agent/execenv":12.16,` +
		`"agent/internal/delegatestore":2,"agent/internal/jobstore":2,"agent/sandbox":4,"llm":8.95,"llm/providers/google":2,` +
		`"llm/providers/internal/protocolhttp":2,"llm/registry":20.54}}`
	normal := map[string]float64{
		"agent/doctor": 2.5, "agent/execenv": 14.09, "agent/internal/delegatestore": 2.17, "agent/internal/jobstore": 2.25,
		"agent/sandbox": 4.8, "llm": 4.79, "llm/providers/google": 1.93, "llm/providers/internal/protocolhttp": 2.17, "llm/registry": 16.31,
	}
	slow := map[string]float64{
		"agent/doctor": 3.84, "agent/execenv": 18.94, "agent/internal/delegatestore": 3.44, "agent/internal/jobstore": 3.06,
		"agent/sandbox": 5.91, "llm": 5.87, "llm/providers/google": 2.68, "llm/providers/internal/protocolhttp": 2.99, "llm/registry": 21.75,
	}
	for _, tc := range []struct {
		name    string
		rest    map[string]float64
		agent   [2]float64
		factors map[string]float64
		failed  []string
	}{
		{"a normal runner", normal, [2]float64{121.65, 121.66}, nil, nil},
		{"a slow runner", slow, [2]float64{135.29, 135.3}, nil, nil},
		{"a dearer package on a normal runner", normal, [2]float64{121.65, 121.66}, map[string]float64{"agent/execenv": 1.6}, []string{"agent/execenv"}},
		{"a package whose own cost would lift the median", normal, [2]float64{121.65, 121.66}, map[string]float64{"llm/registry": 2}, []string{"llm/registry"}},
		{"a dearer package on a slow runner", slow, [2]float64{135.29, 135.3}, map[string]float64{"agent/execenv": 1.6}, []string{"agent/execenv"}},
		{"a dearer small package on a slow runner", slow, [2]float64{135.29, 135.3}, map[string]float64{"agent/internal/jobstore": 1.6}, []string{"agent/internal/jobstore"}},
		{"a dearer package measured beside a slow runner", slow, [2]float64{400, 400}, nil, []string{"agent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runTimingComparePartsFixture(t, []string{
				fmt.Sprintf("CPU\tagent\t%.2f\n", tc.agent[0]),
				fmt.Sprintf("CPU\tagent\t%.2f\n", tc.agent[1]),
				measuredCPU(tc.rest, tc.factors),
			}, budget, "--check", "--strict")
			if (code != 0) != (len(tc.failed) > 0) {
				t.Errorf("exit %d, want failed packages %v\n%s", code, tc.failed, out)
			}
			for pkg := range tc.rest {
				if got, want := strings.Contains(out, "FAIL  "+pkg+":"), slices.Contains(tc.failed, pkg); got != want {
					t.Errorf("%s failed = %v, want %v\n%s", pkg, got, want, out)
				}
			}
		})
	}
}

// TestTimingCompareScalesOnlyByWhatOneRunnerMeasured pins which rows speak for a
// runner's speed when a package is judged: at least three others, each budgeted
// above the floor and measured on that runner alone. The report explains the
// scaling whenever a limit was scaled, however little, and only then.
func TestTimingCompareScalesOnlyByWhatOneRunnerMeasured(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"a":10,"b":10,"c":10,"d":10,"split":10,"tiny1":2,"tiny2":2,"tiny3":2}}`
	const slow = "CPU\ta\t20\nCPU\tb\t20\nCPU\tc\t20\n"
	for _, tc := range []struct {
		name     string
		parts    []string
		wantOK   bool
		wantNote bool
	}{
		{"four packages on a slow runner", []string{slow + "CPU\td\t20\n"}, true, true},
		{"three packages", []string{slow}, false, false},
		{"three packages within their budgets", []string{"CPU\ta\t12\nCPU\tb\t12\nCPU\tc\t12\n"}, true, false},
		{"a dearer package on a slightly slow runner", []string{"CPU\ta\t10.5\nCPU\tb\t10.5\nCPU\tc\t10.5\nCPU\td\t16\n"}, false, true},
		{"a runner no slower than the budgets", []string{"CPU\ta\t10\nCPU\tb\t10\nCPU\tc\t10\nCPU\td\t16\n"}, false, false},
		{"packages on the budget floor", []string{slow + "CPU\ttiny1\t4\nCPU\ttiny2\t4\nCPU\ttiny3\t4\n"}, false, true},
		{"a package another runner shares", []string{slow + "CPU\tsplit\t9\n", "CPU\tsplit\t0.5\n"}, false, true},
		{"a slow runner beside a normal one", []string{slow + "CPU\td\t20\nCPU\tsplit\t10\n", "CPU\tsplit\t5\n"}, true, true},
		{"a slow runner's share is scaled and the other's is not", []string{slow + "CPU\td\t20\nCPU\tsplit\t10\n", "CPU\tsplit\t11\n"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runTimingComparePartsFixture(t, tc.parts, budget, "--check", "--strict")
			if (code == 0) != tc.wantOK {
				t.Errorf("exit %d, want success = %v\n%s", code, tc.wantOK, out)
			}
			if got := strings.Contains(out, "NOTE  "); got != tc.wantNote {
				t.Errorf("reported scaled limits = %v, want %v\n%s", got, tc.wantNote, out)
			}
		})
	}
}

// TestTimingCompareFailureNamesTheLimitItApplied pins that a failure on a slow
// runner reports the limit scaled for that runner, for a package and for a named
// test, so that it cannot contradict the note that says limits are scaled.
func TestTimingCompareFailureNamesTheLimitItApplied(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeiling":{"TestClassed":20},"packages":{"a":10,"b":10,"c":10,"d":10},"wallPackages":{"a":10,"b":10,"c":10,"d":10}}`
	const slow = "CPU\ta\t12\nCPU\tb\t12\nCPU\tc\t12\nSUM\ta\t14\nSUM\tb\t14\nSUM\tc\t14\nSUM\td\t14\n"
	for _, tc := range []struct {
		name, rows, subject, unit string
		measured, limit           string
	}{
		{"a package on a slow runner", slow + "CPU\td\t19\n", "d:", "x", "1.90", "1.8"},
		{"a package on a normal runner", "CPU\td\t19\n", "d:", "x", "1.90", "1.5"},
		{"a named test on a slow runner", slow + "CPU\td\t12\nTEST\td\tTestClassed\t29\n", "TestClassed", "s", "29.00", "28"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out := runTimingCompareFixture(t, tc.rows, budget, "--check", "--strict")
			var failures []string
			for line := range strings.Lines(out) {
				if strings.HasPrefix(line, "FAIL") {
					failures = append(failures, line)
				}
			}
			if len(failures) != 1 || !strings.Contains(failures[0], tc.subject) {
				t.Fatalf("failures %q, want one about %s\n%s", failures, tc.subject, out)
			}
			numbers := regexp.MustCompile(`([\d.]+)`+tc.unit+`\b`).FindAllStringSubmatch(failures[0], -1)
			var got []string
			for _, number := range numbers {
				got = append(got, number[1])
			}
			if !slices.Contains(got, tc.measured) || !slices.Contains(got, tc.limit) {
				t.Errorf("the failure names %v, want the measured %s and the applied limit %s\n%s", got, tc.measured, tc.limit, failures[0])
			}
		})
	}
}

// TestTimingCompareScalesCeilingsByTheTestsOwnRunner pins the same rule for the
// named per-test ceilings, which are wall times.
func TestTimingCompareScalesCeilingsByTheTestsOwnRunner(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeiling":{"TestClassed":20},"wallPackages":{"a":10,"b":10,"c":10,"d":10,"e":10}}`
	const slow = "SUM\ta\t20\nSUM\tb\t20\nSUM\tc\t20\nSUM\td\t20\n"
	const breach = "CPU\t%[1]s\t1\nTEST\t%[1]s\tTestClassed\t39\n"
	if code, out := runTimingComparePartsFixture(t, []string{slow + fmt.Sprintf(breach, "a"), "SUM\te\t10\n"}, budget, "--check", "--strict"); code != 0 {
		t.Errorf("a test slowed by its own runner failed: exit %d\n%s", code, out)
	}
	if code, out := runTimingComparePartsFixture(t, []string{slow, "SUM\te\t10\n" + fmt.Sprintf(breach, "e")}, budget, "--check", "--strict"); code != 1 {
		t.Errorf("a slow test passed because another runner was slow: exit %d\n%s", code, out)
	}
}

// TestTimingCompareCeilings pins the per-test rules: a named test (or subtest of
// one) is enforced, while a test named nowhere warns in every posture.
func TestTimingCompareCeilings(t *testing.T) {
	measured := func(name, secs string) string {
		return "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\t" + name + "\t" + secs + "\n"
	}
	const budget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,` +
		`"perTestCeiling":{"TestClassed":30},"packages":{"pkg":100}}`
	if code, out := runTimingCompareFixture(t, measured("TestClassed", "31.00"), budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL") {
		t.Fatalf("a named-ceiling breach did not fail: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, measured("TestClassed/shadow", "31.00"), budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL") {
		t.Fatalf("a subtest over its parent's ceiling did not fail: exit %d\n%s", code, out)
	}
	code, out := runTimingCompareFixture(t, measured("TestUnnamed", "9.00"), budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "FAIL") || !strings.Contains(out, "TestUnnamed") {
		t.Fatalf("an unnamed breach was enforced or went unreported: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, measured("TestClassed", "9.00"), budget, "--check", "--strict"); code != 0 || strings.Contains(out, "WARN") {
		t.Fatalf("a named test under its ceiling was not cleared: exit %d\n%s", code, out)
	}
}

// TestTimingCompareMalformedBudgets pins the every-mode broken-config contract:
// each shape exits 1 with a failure naming the file and the offending entry,
// and never reports a comparison verdict.
func TestTimingCompareMalformedBudgets(t *testing.T) {
	const measured = "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestX\t1.00\n"
	for name, tc := range map[string]struct {
		budget string
		names  []string
	}{
		"top level list":       {`[]`, []string{"must be a JSON object", "got list"}},
		"top level int":        {`5`, []string{"got int"}},
		"top level float":      {`1.5`, []string{"got float"}},
		"packages list":        {`{"packages":[]}`, []string{"packages"}},
		"package bool":         {`{"packages":{"slowpkg":true}}`, []string{"slowpkg"}},
		"package null":         {`{"packages":{"slowpkg":null}}`, []string{"slowpkg"}},
		"package infinity":     {`{"packages":{"slowpkg":1e309}}`, []string{"slowpkg", "Infinity"}},
		"package NaN":          {`{"packages":{"slowpkg":NaN}}`, []string{"could not be parsed"}},
		"package huge integer": {`{"packages":{"slowpkg":` + strings.Repeat("9", 400) + `}}`, []string{"slowpkg", "too large for a float"}},
		"duplicate test":       {`{"perTestCeiling":{"TestX":30,"TestX":20},"packages":{"pkg":100}}`, []string{"TestX", "more than once"}},
		"ceiling map null":     {`{"perTestCeiling":null,"packages":{"pkg":100}}`, []string{"perTestCeiling"}},
		"flat ceiling bool":    {`{"perTestCeilingSeconds":true,"packages":{"pkg":100}}`, []string{"perTestCeilingSeconds"}},
		"unparseable":          {`{"packages":`, []string{"could not be parsed"}},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := runTimingCompareFixture(t, measured, tc.budget, "--check", "--strict")
			if code != 1 {
				t.Fatalf("exit = %d, want 1:\n%s", code, out)
			}
			if !strings.Contains(out, "MALFORMED BUDGET") {
				t.Fatalf("the failure did not identify a malformed budget:\n%s", out)
			}
			for _, want := range tc.names {
				if !strings.Contains(out, want) {
					t.Fatalf("the failure does not name %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "Traceback") {
				t.Fatalf("the failure crashed:\n%s", out)
			}
		})
	}
}

// TestTimingCompareBlessKeepsTheCheckedInLayout pins the whole blessed file: key
// order follows the checked-in file, new keys are sorted, Go budgets floor at
// 2.0, web keeps its own number, and the layout is the file's one-space indent —
// the format that keeps a rebaseline from reformatting the file.
func TestTimingCompareBlessKeepsTheCheckedInLayout(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,` +
		`"perTestCeiling":{"TestClassed":20},` +
		`"packages":{"recorded":1},` +
		`"wallPackages":{"recorded":1}}`
	const measured = "SUM\trecorded\t2.50\nCPU\trecorded\t2.50\n" +
		"SUM\tnew\t0.50\nCPU\tnew\t0.50\n" +
		"SUM\tweb\t100.00\n"
	dir := t.TempDir()
	measuredPath := filepath.Join(dir, "measured.tsv")
	budgetPath := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(measuredPath, []byte(measured), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(budgetPath, []byte(budget), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runTimingCompare([]string{"--measured", measuredPath, "--budget", budgetPath, "--bless"}, &stdout, &stderr); code != 0 {
		t.Fatalf("bless exit = %d:\n%s\n%s", code, stdout.String(), stderr.String())
	}
	got, err := os.ReadFile(budgetPath)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
 "metric": "package-cpu-seconds",
 "perTestCeilingSeconds": 3,
 "perTestCeiling": {
  "TestClassed": 20
 },
 "packages": {
  "recorded": 2.5,
  "new": 2.0
 },
 "wallPackages": {
  "recorded": 2.5,
  "new": 2.0,
  "web": 100.0
 }
}
`
	if string(got) != want {
		t.Fatalf("blessed budget:\n%s\nwant:\n%s", got, want)
	}
}

// TestTimingCompareBlessFullDropsUnmeasured pins the full-surface rule: a full
// bless drops an entry go list no longer reports and stamps the metric marker.
func TestTimingCompareBlessFullDropsUnmeasured(t *testing.T) {
	const measured = "SUM\ta\t1.00\nCPU\ta\t1.00\n"
	dir := t.TempDir()
	measuredPath := filepath.Join(dir, "measured.tsv")
	budgetPath := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(measuredPath, []byte(measured), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(budgetPath, []byte(`{"packages":{"gone":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runTimingCompare([]string{"--measured", measuredPath, "--budget", budgetPath, "--bless", "--bless-full"}, &stdout, &stderr); code != 0 {
		t.Fatalf("bless exit = %d:\n%s\n%s", code, stdout.String(), stderr.String())
	}
	got, _ := os.ReadFile(budgetPath)
	if strings.Contains(string(got), "gone") {
		t.Fatalf("a full bless kept an unmeasured entry:\n%s", got)
	}
	if !strings.Contains(string(got), `"metric": "package-cpu-seconds"`) {
		t.Fatalf("a full bless did not stamp the metric marker:\n%s", got)
	}
}

// TestTimingCompareNoBaselineAlwaysExitsZero pins the deliberate green-tree
// warn state: with no packages recorded, even --check --strict exits 0.
func TestTimingCompareNoBaselineAlwaysExitsZero(t *testing.T) {
	code, out := runTimingCompareFixture(t, "SUM\ta\t100.00\nCPU\ta\t100.00\n", `{}`, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "NO BASELINE") {
		t.Fatalf("no-baseline run = exit %d:\n%s", code, out)
	}
}

// TestTimingCompareBrokenMeasurement pins the completeness half: a Go package
// that ran tests without a CPU row fails in every mode before the budget is
// read, even when the budget itself would also be unusable.
func TestTimingCompareBrokenMeasurement(t *testing.T) {
	code, out := runTimingCompareFixture(t, "SUM\tpkg\t0.10\nTEST\tpkg\tTestX\t0.10\n", `{}`)
	if code != 1 || !strings.Contains(out, "BROKEN MEASUREMENT") {
		t.Fatalf("missing CPU row = exit %d:\n%s", code, out)
	}
}

// TestTimingCompareDuplicateKeysKeepTheLast pins json.load's duplicate-key rule
// by behaviour: a later package budget is the one enforced.
func TestTimingCompareDuplicateKeysKeepTheLast(t *testing.T) {
	const measured = "SUM\ta\t2.00\nCPU\ta\t2.00\n"
	const budget = `{"metric":"package-cpu-seconds","packages":{"a":10,"a":1}}`
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "FAIL  a") {
		t.Fatalf("the last duplicate key was not enforced: exit %d\n%s", code, out)
	}
}

// TestTimingBudgetJSONRejectsMalformedDocuments pins the syntax failures that
// must make the budget a malformed config rather than an empty one, including
// the Python-only NaN and Infinity literals the old parser accepted.
func TestTimingBudgetJSONRejectsMalformedDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":            ``,
		"unterminated":     `{"a":`,
		"unterminated str": `"abc`,
		"invalid escape":   `"\q"`,
		"leading zero":     `01`,
		"trailing comma":   `[1,]`,
		"extra data":       `{"a":1} garbage`,
		"NaN literal":      `{"a":NaN}`,
		"Infinity literal": `{"a":Infinity}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseJSONDocument([]byte(doc)); err == nil {
				t.Fatalf("parseJSONDocument accepted malformed JSON %q", doc)
			}
		})
	}
}

// TestTimingBudgetJSONKeepsOrderAndLastDuplicate pins the two structural
// properties the bless path and the duplicate-ceiling check rely on: members
// stay in file order, and a lookup by key returns the last occurrence.
func TestTimingBudgetJSONKeepsOrderAndLastDuplicate(t *testing.T) {
	doc, err := parseJSONDocument([]byte(`{"a":1,"b":2,"a":3}`))
	if err != nil {
		t.Fatal(err)
	}
	obj, ok := doc.(*jsonObject)
	if !ok {
		t.Fatalf("document = %T, want *jsonObject", doc)
	}
	if len(obj.members) != 3 || obj.members[0].key != "a" || obj.members[1].key != "b" || obj.members[2].key != "a" {
		t.Fatalf("members = %+v, want a, b, a in file order", obj.members)
	}
	got, _ := obj.member("a")
	if value, ok := got.(json.Number); !ok || value != "3" {
		t.Fatalf("member(a) = %v, want the last value 3", got)
	}
}

// TestTimingBudgetJSONRoundTripsTheCheckedInFile pins the bless format against
// the real budget: decoding and re-encoding testing-budget.json must reproduce
// it byte for byte, so a rebaseline rewrites numbers and never reformats or
// reorders the hand-edited file.
func TestTimingBudgetJSONRoundTripsTheCheckedInFile(t *testing.T) {
	path := filepath.Join("..", "..", "testing-budget.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := parseJSONDocument(raw)
	if err != nil {
		t.Fatalf("testing-budget.json does not parse: %v", err)
	}
	budget, ok := doc.(*jsonObject)
	if !ok {
		t.Fatalf("testing-budget.json top level = %s, want an object", typeName(doc))
	}
	out := filepath.Join(t.TempDir(), "testing-budget.json")
	if err := writeTimingBudget(out, budget); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, raw) {
		at := 0
		for at < len(got) && at < len(raw) && got[at] == raw[at] {
			at++
		}
		end := min(at+40, len(got))
		t.Fatalf("re-encoding testing-budget.json changed its bytes at byte %d:\ngot  %q", at, got[at:end])
	}
}

// TestTimingBudgetBlessRefusesNonFiniteMeasurement pins the encoding/json
// boundary: the budget file no longer accepts Python's Infinity/NaN literals, so
// a bless whose measurement carries one refuses to write rather than emitting a
// budget the next run would reject.
func TestTimingBudgetBlessRefusesNonFiniteMeasurement(t *testing.T) {
	dir := t.TempDir()
	measuredPath := filepath.Join(dir, "measured.tsv")
	budgetPath := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(measuredPath, []byte("SUM\tpkg\tNaN\nCPU\tpkg\tNaN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const original = "{}\n"
	if err := os.WriteFile(budgetPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runTimingCompare([]string{"--measured", measuredPath, "--budget", budgetPath, "--bless"}, &stdout, &stderr); code != 1 {
		t.Fatalf("bless over a non-finite measurement = exit %d, want 1:\n%s%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "non-finite") {
		t.Fatalf("the refusal does not name the non-finite budget:\n%s", stderr.String())
	}
	got, err := os.ReadFile(budgetPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("--bless rewrote the budget from a non-finite measurement:\n%s", got)
	}
}

func TestTimingBudgetBlessPreservesEmptyArray(t *testing.T) {
	dir := t.TempDir()
	measuredPath := filepath.Join(dir, "measured.tsv")
	budgetPath := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(measuredPath, []byte("SUM\tpkg\t1.0\nCPU\tpkg\t1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const original = "{\n \"_notes\": [],\n \"_empty\": null,\n \"packages\": {}\n}\n"
	if err := os.WriteFile(budgetPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runTimingCompare([]string{"--measured", measuredPath, "--budget", budgetPath, "--bless"}, &stdout, &stderr); code != 0 {
		t.Fatalf("bless exited %d:\n%s%s", code, stdout.String(), stderr.String())
	}
	got, err := os.ReadFile(budgetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte(`"_notes": []`)) {
		t.Fatalf("empty array was not preserved:\n%s", got)
	}
	if !bytes.Contains(got, []byte(`"_empty": null`)) {
		t.Fatalf("explicit null was not preserved:\n%s", got)
	}
}
