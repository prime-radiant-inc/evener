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
	code, out, _ := runTimingCompareFixtureKeepingBudget(t, parts, budget, args...)
	return code, out
}

// runTimingCompareFixtureKeepingBudget is runTimingComparePartsFixture that also
// returns the budget file's bytes after the run, for the modes that may rewrite
// it.
func runTimingCompareFixtureKeepingBudget(t *testing.T, parts []string, budget string, args ...string) (int, string, string) {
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
	after, err := os.ReadFile(budgetPath)
	if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), string(after)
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
	if code, out := runTimingCompareFixture(t, run("36.00"), budget, "--check", "--strict"); code != 0 || strings.Contains(out, "FAIL") || strings.Contains(out, "WARN") {
		t.Fatalf("a package at 1.8x wall with unchanged CPU failed: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, run("60.00"), budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL  e") || strings.Contains(out, "OK    e") {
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
	if code, out := runTimingCompareFixture(t, measured("TestClassed/shadow/deeper", "31.00"), budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL") {
		t.Fatalf("a nested subtest over its ancestor's ceiling did not fail: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, measured("TestUnnamed", "3.20"), budget, "--check", "--strict"); code != 0 || !strings.Contains(out, "WARN") {
		t.Fatalf("an unnamed test just over the flat ceiling was not reported: exit %d\n%s", code, out)
	}
	code, out := runTimingCompareFixture(t, measured("TestUnnamed", "9.00"), budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "FAIL") || !strings.Contains(out, "TestUnnamed") {
		t.Fatalf("an unnamed breach was enforced or went unreported: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, measured("TestClassed", "30.00"), budget, "--check", "--strict"); code != 0 || strings.Contains(out, "WARN") || strings.Contains(out, "FAIL") {
		t.Fatalf("a named test exactly at its ceiling was not cleared: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, measured("TestClassed", "9.00"), budget, "--check", "--strict"); code != 0 || strings.Contains(out, "WARN") {
		t.Fatalf("a named test under its ceiling was not cleared: exit %d\n%s", code, out)
	}
}

// hugeIntegerSeconds is a JSON integer too large to convert to a float.
var hugeIntegerSeconds = strings.Repeat("9", 400)

// TestTimingCompareMalformedBudgets pins the every-mode broken-config contract:
// each shape exits 1 in a bare run, a warn-only check, a strict check and a
// bless, with a failure naming the file and the offending entry, and a bless
// leaves the file's bytes alone.
func TestTimingCompareMalformedBudgets(t *testing.T) {
	const measured = "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestX\t1.00\n"
	type malformed struct {
		budget string
		names  []string
	}
	cases := map[string]malformed{
		"top level list":       {`[]`, []string{"must be a JSON object", "got list"}},
		"top level int":        {`5`, []string{"got int"}},
		"top level float":      {`1.5`, []string{"got float"}},
		"top level string":     {`"x"`, nil},
		"top level null":       {`null`, nil},
		"top level bool":       {`true`, nil},
		"duplicate test":       {`{"perTestCeiling":{"TestX":30,"TestX":20},"packages":{"pkg":100}}`, []string{"TestX", "more than once"}},
		"ceiling map null":     {`{"perTestCeiling":null,"packages":{"pkg":100}}`, []string{"perTestCeiling"}},
		"unparseable":          {`{"packages":`, []string{"could not be parsed"}},
		"unclosed object":      {`{ "packages": { "pkg": 1 }`, []string{"could not be parsed"}},
		"package NaN":          {`{"packages":{"slowpkg":NaN}}`, []string{"could not be parsed"}},
		"package infinity":     {`{"packages":{"slowpkg":1e309}}`, []string{"slowpkg", "Infinity"}},
		"package huge integer": {`{"packages":{"slowpkg":` + hugeIntegerSeconds + `}}`, []string{"slowpkg", "too large for a float"}},
		"wall packages list":   {`{"wallPackages":[]}`, []string{"wallPackages"}},
		"wall package string":  {`{"wallPackages":{"slowpkg":"x"}}`, []string{"wallPackages", "slowpkg"}},
	}
	for _, value := range []string{`[]`, `0`, `false`, `""`, `null`, `"x"`, `5`, `true`} {
		cases["packages "+value] = malformed{`{"packages":` + value + `}`, []string{"packages"}}
	}
	for _, value := range []string{`"x"`, `true`, `null`, `[]`, `{}`} {
		cases["package "+value] = malformed{`{"metric":"package-cpu-seconds","packages":{"slowpkg":` + value + `}}`, []string{"slowpkg"}}
	}
	for _, value := range []string{`["nope"]`, `[]`, `false`, `0`, `""`, `"a string"`, `null`} {
		cases["ceiling map "+value] = malformed{`{"perTestCeiling":` + value + `,"packages":{"pkg":100}}`, []string{"perTestCeiling"}}
	}
	for name, value := range map[string]string{
		"bool": `true`, "string": `"30"`, "null": `null`, "list": `[30]`,
		"infinity": `1e309`, "NaN": `NaN`, "huge integer": hugeIntegerSeconds,
	} {
		names := []string{"TestClassed"}
		if name == "NaN" {
			names = []string{"could not be parsed"} // not JSON, so no member is read
		}
		cases["ceiling value "+name] = malformed{`{"perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":` + value + `},"packages":{"pkg":100}}`, names}
	}
	for name, value := range map[string]string{
		"bool": `true`, "string": `"x"`, "null": `null`, "list": `[]`, "object": `{}`,
		"infinity": `1e309`, "NaN": `NaN`, "huge integer": hugeIntegerSeconds,
	} {
		names := []string{"perTestCeilingSeconds"}
		if name == "NaN" {
			names = []string{"could not be parsed"} // not JSON, so no member is read
		}
		cases["flat ceiling "+name] = malformed{`{"perTestCeilingSeconds":` + value + `,"packages":{"pkg":100}}`, names}
	}
	for _, posture := range []struct {
		name string
		args []string
	}{
		{"bare", nil},
		{"warn-only", []string{"--check"}},
		{"strict", []string{"--check", "--strict"}},
		{"bless", []string{"--bless"}},
	} {
		for name, tc := range cases {
			t.Run(posture.name+"/"+name, func(t *testing.T) {
				code, out, after := runTimingCompareFixtureKeepingBudget(t, []string{measured}, tc.budget, posture.args...)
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
				if after != tc.budget {
					t.Fatalf("the budget file changed:\n%s", after)
				}
			})
		}
	}
}

// TestTimingCompareUnarmedBudgetsKeepTheNoBaselineState pins the values the
// malformed-budget rule must not reject: a budget file that does not exist, an
// empty object, a ceiling map with no packages and an empty packages map record
// no baseline, which exits 0 even strict.
func TestTimingCompareUnarmedBudgetsKeepTheNoBaselineState(t *testing.T) {
	const measured = "SUM\tpkg\t100.00\n"
	for name, budget := range map[string]string{
		"empty object":      `{}`,
		"flat ceiling only": `{"perTestCeilingSeconds":3}`,
		"empty packages":    `{"packages":{}}`,
		"ceiling map only":  `{"perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":20}}`,
		"real map":          `{"packages":{"pkg":100}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict"); code != 0 {
				t.Fatalf("exit = %d, want 0:\n%s", code, out)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		dir := t.TempDir()
		measuredPath := filepath.Join(dir, "measured.tsv")
		if err := os.WriteFile(measuredPath, []byte(measured), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		args := []string{"--measured", measuredPath, "--budget", filepath.Join(dir, "absent.json"), "--check", "--strict"}
		if code := runTimingCompare(args, &stdout, &stderr); code != 0 {
			t.Fatalf("exit = %d, want 0:\n%s%s", code, stdout.String(), stderr.String())
		}
	})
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
	for _, args := range [][]string{nil, {"--check"}, {"--check", "--strict"}} {
		code, out := runTimingCompareFixture(t, "SUM\tpkg\t0.10\nTEST\tpkg\tTestX\t0.10\n", `{}`, args...)
		if code != 1 || !strings.Contains(out, "BROKEN MEASUREMENT") {
			t.Fatalf("missing CPU row with %v = exit %d:\n%s", args, code, out)
		}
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
	for name, rows := range map[string]string{
		"cpu and wall": "SUM\tpkg\tNaN\nCPU\tpkg\tNaN\n",
		"cpu only":     "SUM\tpkg\t1\nCPU\tpkg\tNaN\n",
		"wall only":    "SUM\tpkg\tNaN\nCPU\tpkg\t1\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			measuredPath := filepath.Join(dir, "measured.tsv")
			budgetPath := filepath.Join(dir, "budget.json")
			if err := os.WriteFile(measuredPath, []byte(rows), 0o644); err != nil {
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
		})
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

// perPackageCPUBudget budgets five packages on CPU time and on wall time (the
// backstop), each big enough to count toward a run's slowdown, plus the
// frontend's wall-only row.
const perPackageCPUBudget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,` +
	`"perTestCeiling":{"TestClassed":20},` +
	`"packages":{"a":10,"b":10,"c":10,"d":10,"e":10},` +
	`"wallPackages":{"a":20,"b":20,"c":20,"d":20,"e":20,"web":100}}`

// fivePackageRun is a measurement of perPackageCPUBudget's packages with package
// e's CPU and wall seconds given, and every other package exactly on budget.
func fivePackageRun(eCPU, eWall string) string {
	var b strings.Builder
	for _, pkg := range []string{"a", "b", "c", "d"} {
		b.WriteString("SUM\t" + pkg + "\t20.00\nCPU\t" + pkg + "\t10.00\nTEST\t" + pkg + "\tTestX\t0.10\n")
	}
	b.WriteString("SUM\te\t" + eWall + "\nCPU\te\t" + eCPU + "\nTEST\te\tTestX\t0.10\n")
	return b.String()
}

// TestTimingCompareFailsAPackageWhoseCPUDoubles pins the CPU limit at a margin
// a loosened ratio would pass: twice the budget, with every neighbour on budget.
func TestTimingCompareFailsAPackageWhoseCPUDoubles(t *testing.T) {
	code, out := runTimingCompareFixture(t, fivePackageRun("20.00", "20.00"), perPackageCPUBudget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "FAIL  e") || strings.Contains(out, "OK    e") {
		t.Fatalf("a package whose CPU doubled: exit %d\n%s", code, out)
	}
}

// TestTimingCompareWebRowKeepsTheWallRule pins the row with no CPU measurement:
// 1.6x of its wall budget fails and 1.3x warns without failing.
func TestTimingCompareWebRowKeepsTheWallRule(t *testing.T) {
	code, out := runTimingCompareFixture(t, fivePackageRun("10.00", "20.00")+"SUM\tweb\t160.00\n", perPackageCPUBudget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "FAIL  web") {
		t.Fatalf("the web row at 1.6x of its wall budget: exit %d\n%s", code, out)
	}
	code, out = runTimingCompareFixture(t, fivePackageRun("10.00", "20.00")+"SUM\tweb\t130.00\n", perPackageCPUBudget, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "WARN  web") || strings.Contains(out, "FAIL") {
		t.Fatalf("the web row at 1.3x of its wall budget: exit %d\n%s", code, out)
	}
}

// TestTimingCompareStaleWebRowWarns pins the wall-only row under a budget with no
// metric marker: the over-ratio is reported with its numbers and not enforced.
func TestTimingCompareStaleWebRowWarns(t *testing.T) {
	code, out := runTimingCompareFixture(t, "SUM\tweb\t10.00\n", `{"perTestCeilingSeconds":3,"wallPackages":{"web":1}}`, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "WARN  web") || strings.Contains(out, "FAIL") {
		t.Fatalf("a stale web row: exit %d\n%s", code, out)
	}
}

// TestTimingCompareScalesTheCPULimitByTheCPUMedian pins that slower hardware
// raises every package's CPU at once: the CPU median scales the CPU limit, so a
// uniformly slower run passes and an outlier on it still fails.
func TestTimingCompareScalesTheCPULimitByTheCPUMedian(t *testing.T) {
	slow := fivePackageRun("20.00", "40.00")
	for _, pkg := range []string{"a", "b", "c", "d"} {
		slow = strings.Replace(slow, "CPU\t"+pkg+"\t10.00", "CPU\t"+pkg+"\t20.00", 1)
	}
	if code, out := runTimingCompareFixture(t, slow, perPackageCPUBudget, "--check", "--strict"); code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("a uniformly 2x-CPU run: exit %d\n%s", code, out)
	}
	outlier := strings.Replace(slow, "CPU\te\t20.00", "CPU\te\t40.00", 1)
	if code, out := runTimingCompareFixture(t, outlier, perPackageCPUBudget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL  e") {
		t.Fatalf("a 2x-CPU outlier on a 2x run: exit %d\n%s", code, out)
	}
}

// TestTimingCompareScalesTheBackstopAndClassesByTheWallMedian pins that a runner
// where every package waits longer raises the wall median, which scales the
// backstop and the named test ceilings and leaves the CPU limit alone.
func TestTimingCompareScalesTheBackstopAndClassesByTheWallMedian(t *testing.T) {
	busy := fivePackageRun("10.00", "60.00")
	for _, pkg := range []string{"a", "b", "c", "d"} {
		busy = strings.Replace(busy, "SUM\t"+pkg+"\t20.00", "SUM\t"+pkg+"\t60.00", 1)
	}
	if code, out := runTimingCompareFixture(t, busy+"CPU\ta\t1.00\nTEST\ta\tTestClassed\t50.00\n", perPackageCPUBudget, "--check", "--strict"); code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("a uniformly 3x-wall run: exit %d\n%s", code, out)
	}
	cpuOutlier := strings.Replace(busy, "CPU\te\t10.00", "CPU\te\t20.00", 1)
	if code, out := runTimingCompareFixture(t, cpuOutlier, perPackageCPUBudget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL  e") {
		t.Fatalf("a 2x-CPU package on a 3x-wall run: exit %d\n%s", code, out)
	}
}

// TestTimingCompareScalesCeilingsOfAFourPackageLane pins that a uniformly slow
// run of the four packages the nonroot lane budgets above the floor is
// forgiven, a named test's ceiling included.
func TestTimingCompareScalesCeilingsOfAFourPackageLane(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,` +
		`"perTestCeiling":{"TestClassed":20},` +
		`"wallPackages":{"agent":130,"agent/execenv":10,"llm":15,"llm/registry":6,"small":2}}`
	const measured = "SUM\tagent\t260.00\nSUM\tagent/execenv\t20.00\nSUM\tllm\t30.00\nSUM\tllm/registry\t12.00\nSUM\tsmall\t1.00\n" +
		"CPU\tagent\t1.00\nTEST\tagent\tTestClassed\t39.00\n"
	if code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict"); code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("a uniformly slow four-package lane: exit %d\n%s", code, out)
	}
}

// TestTimingCompareStaleRatiosDoNotScaleNamedCeilings pins that package ratios
// against a budget with no metric marker say nothing about the runner, so they
// do not stretch a named test's ceiling.
func TestTimingCompareStaleRatiosDoNotScaleNamedCeilings(t *testing.T) {
	const budget = `{"perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":20},` +
		`"wallPackages":{"a":10,"b":10,"c":10,"d":10,"e":10}}`
	const measured = "SUM\ta\t20.00\nSUM\tb\t20.00\nSUM\tc\t20.00\nSUM\td\t20.00\nSUM\te\t30.00\n" +
		"CPU\ta\t1.00\nTEST\ta\tTestClassed\t25.00\n"
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "TestClassed") {
		t.Fatalf("a named breach passed because stale package ratios scaled its ceiling: exit %d\n%s", code, out)
	}
}

// TestTimingCompareReadsTheLastCeilingMap pins that the map a JSON parser keeps,
// the last one, is the one enforced: an empty map above a populated one must
// not drop the ceilings to warn-only.
func TestTimingCompareReadsTheLastCeilingMap(t *testing.T) {
	budget := `{"perTestCeilingSeconds":3,"perTestCeiling":{},` +
		`"perTestCeiling":{"TestClassed":30,"TestOther":30},"packages":{"pkg":100}}`
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestClassed\t31.00\n"
	if code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL  pkg: test TestClassed") {
		t.Fatalf("the later ceiling map was not enforced: exit %d\n%s", code, out)
	}
}

// TestTimingCompareFindsTheCeilingMapByKey pins that the ceiling map is located
// structurally: the key's name inside another member's value displaces nothing.
func TestTimingCompareFindsTheCeilingMapByKey(t *testing.T) {
	budget := `{"perTestCeiling":{"TestClassed":30},"note":"perTestCeiling","packages":{"pkg":100}}`
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestClassed\t20.00\n"
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "WARN") || strings.Contains(out, "FAIL") {
		t.Fatalf("the metadata mention displaced the ceiling map: exit %d\n%s", code, out)
	}
}

// TestTimingCompareKeepsAHugeFiniteCeiling pins that a very large but finite
// ceiling is valid: it only disables that test's enforcement.
func TestTimingCompareKeepsAHugeFiniteCeiling(t *testing.T) {
	budget := `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":1e300},"packages":{"pkg":100}}`
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestClassed\t1000.00\n"
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "FAIL") || strings.Contains(out, "WARN") {
		t.Fatalf("a huge finite ceiling: exit %d\n%s", code, out)
	}
}

// TestTimingCompareWarnOnlyRunReportsANamedCeilingBreach pins the non-strict
// posture: a named breach prints its FAIL verdict and the run exits 0, bare or
// with --check.
func TestTimingCompareWarnOnlyRunReportsANamedCeilingBreach(t *testing.T) {
	budget := `{"perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":30},"packages":{"pkg":100}}`
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestClassed\t31.00\n"
	for _, args := range [][]string{nil, {"--check"}} {
		code, out := runTimingCompareFixture(t, measured, budget, args...)
		if code != 0 || !strings.Contains(out, "FAIL  pkg: test TestClassed") {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
	}
}

// TestTimingCompareBlessKeepsWhatItDidNotMeasure pins a narrowed bless: it keeps
// the unmeasured entries and the ceiling map, keeps the metric marker of a file
// already in CPU units, and does not stamp one onto a file still in old units.
func TestTimingCompareBlessKeepsWhatItDidNotMeasure(t *testing.T) {
	const ceilings = `"perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":20},"packages":{"example.com/other":1}`
	_, _, marked := runTimingCompareFixtureKeepingBudget(t, []string{""}, `{"metric":"package-cpu-seconds",`+ceilings+`}`, "--bless")
	for _, want := range []string{`"metric": "package-cpu-seconds"`, `"example.com/other": 1`, `"TestClassed": 20`} {
		if !strings.Contains(marked, want) {
			t.Errorf("a narrowed bless of a marked file lost %s:\n%s", want, marked)
		}
	}
	_, _, stale := runTimingCompareFixtureKeepingBudget(t, []string{""}, `{`+ceilings+`}`, "--bless")
	if strings.Contains(stale, `"metric"`) {
		t.Errorf("a narrowed bless of a stale file stamped the metric marker:\n%s", stale)
	}
	_, _, bare := runTimingCompareFixtureKeepingBudget(t, []string{""}, `{"packages":{"example.com/other":1}}`, "--bless")
	if !strings.Contains(bare, `"perTestCeilingSeconds": 2.0`) {
		t.Errorf("a bless did not record the default flat ceiling:\n%s", bare)
	}
}

// TestTimingCompareBlessFullKeepsAPackageWithNoDuration pins that a package
// whose rows carry no duration (a package with no test files) is still measured,
// so a full bless does not drop its entry as a package go list no longer reports.
func TestTimingCompareBlessFullKeepsAPackageWithNoDuration(t *testing.T) {
	budget := `{"wallPackages":{"example.com/empty":5,"example.com/gone":5}}`
	_, _, after := runTimingCompareFixtureKeepingBudget(t, []string{"PKG\texample.com/empty\nSUM\texample.com/other\t0.10\n"}, budget, "--bless", "--bless-full")
	if !strings.Contains(after, `"example.com/empty"`) || strings.Contains(after, `"example.com/gone"`) {
		t.Fatalf("a full bless did not keep exactly the measured package:\n%s", after)
	}
}

// TestTimingCompareNoBaselineExitsZeroEvenForANamedCeilingBreach pins that with
// no packages recorded, nothing is enforced: the breach is reported and the
// strict check still exits 0.
func TestTimingCompareNoBaselineExitsZeroEvenForANamedCeilingBreach(t *testing.T) {
	budget := `{"perTestCeilingSeconds":3,"perTestCeiling":{"TestClassed":30}}`
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestClassed\t31.00\n"
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "FAIL  pkg: test TestClassed") {
		t.Fatalf("a named breach with no baseline: exit %d\n%s", code, out)
	}
}

// TestTimingCompareWebRowsNeedNoCPURow pins that the frontend's test rows are
// not a broken measurement: only a Go package must carry a CPU row.
func TestTimingCompareWebRowsNeedNoCPURow(t *testing.T) {
	code, out := runTimingCompareFixture(t, "SUM\tweb\t10.00\nTEST\tweb\tsome test\t0.10\n",
		`{"metric":"package-cpu-seconds","wallPackages":{"web":100}}`, "--check", "--strict")
	if code != 0 || strings.Contains(out, "BROKEN MEASUREMENT") {
		t.Fatalf("web test rows without a CPU row: exit %d\n%s", code, out)
	}
}

// TestTimingCompareRejectsABrokenMeasurementRow pins the measurement's own
// shape: a row of a known kind with the wrong field count or an unusable
// duration is a broken measurement in every posture, while a row of an unknown
// kind is ignored.
func TestTimingCompareRejectsABrokenMeasurementRow(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"pkg":100}}`
	const valid = "SUM\tpkg\t1\nCPU\tpkg\t1\n"
	for name, rows := range map[string]string{
		"SUM with no duration":  "SUM\tpkg\n",
		"CPU with extra field":  "CPU\tpkg\t1\textra\n",
		"CPU duration":          "CPU\tpkg\tfast\n",
		"SUM duration":          "SUM\tpkg\tfast\n",
		"TEST with no duration": valid + "TEST\tpkg\tTestX\n",
		"TEST with extra field": valid + "TEST\tpkg\tTestX\t1\textra\n",
		"TEST duration":         valid + "TEST\tpkg\tTestX\tfast\n",
		"PKG with no package":   "PKG\n",
	} {
		for _, args := range [][]string{nil, {"--check"}, {"--check", "--strict"}} {
			if code, out := runTimingCompareFixture(t, rows, budget, args...); code != 1 {
				t.Errorf("%s with %v: exit %d, want 1\n%s", name, args, code, out)
			}
		}
	}
	if code, out := runTimingCompareFixture(t, "NOTE\tsomething\nSUM\tpkg\t1\nCPU\tpkg\t1\n", budget, "--check", "--strict"); code != 0 {
		t.Errorf("a row of an unknown kind was not ignored: exit %d\n%s", code, out)
	}
}

// TestTimingCompareRefusesAMissingMeasuredFileAndBadUsage pins the exits that
// are not a verdict: an unreadable measurement is a failure, and a call without
// a measurement, without a budget or with a stray argument is a usage error.
func TestTimingCompareRefusesAMissingMeasuredFileAndBadUsage(t *testing.T) {
	dir := t.TempDir()
	budget := filepath.Join(dir, "budget.json")
	measured := filepath.Join(dir, "measured.tsv")
	for path, content := range map[string]string{budget: `{}`, measured: ""} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		args []string
		want int
	}{
		"missing measured file": {[]string{"--measured", filepath.Join(dir, "absent.tsv"), "--budget", budget}, 1},
		"no measurement":        {[]string{"--budget", budget}, 2},
		"no budget":             {[]string{"--measured", measured}, 2},
		"stray argument":        {[]string{"--measured", measured, "--budget", budget, "extra"}, 2},
		"unknown flag":          {[]string{"--measured", measured, "--budget", budget, "--nope"}, 2},
	} {
		var stdout, stderr bytes.Buffer
		if code := runTimingCompare(tc.args, &stdout, &stderr); code != tc.want {
			t.Errorf("%s: exit %d, want %d\n%s%s", name, code, tc.want, stdout.String(), stderr.String())
		}
	}
}

// TestTimingCompareWarnsBetweenTheWarnAndFailRatios pins the band between the
// two limits: a package 1.05x over its CPU budget is clean, 1.2x warns without
// failing.
func TestTimingCompareWarnsBetweenTheWarnAndFailRatios(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"pkg":100}}`
	code, out := runTimingCompareFixture(t, "SUM\tpkg\t105\nCPU\tpkg\t105\n", budget, "--check", "--strict")
	if code != 0 || strings.Contains(out, "WARN") || strings.Contains(out, "FAIL") {
		t.Fatalf("1.05x of budget: exit %d\n%s", code, out)
	}
	code, out = runTimingCompareFixture(t, "SUM\tpkg\t120\nCPU\tpkg\t120\n", budget, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "WARN  pkg") || strings.Contains(out, "FAIL") {
		t.Fatalf("1.2x of budget: exit %d\n%s", code, out)
	}
}

// TestTimingCompareReportsAPackageWithNoBudgetEntry pins that a measured package
// the budget does not mention is a warning that never fails, with or without a
// CPU row.
func TestTimingCompareReportsAPackageWithNoBudgetEntry(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"other":10},"wallPackages":{"other":10}}`
	for name, rows := range map[string]string{
		"with a CPU row": "SUM\tpkg\t50\nCPU\tpkg\t50\n",
		"wall only":      "SUM\tpkg\t50\n",
	} {
		code, out := runTimingCompareFixture(t, rows, budget, "--check", "--strict")
		if code != 0 || !strings.Contains(out, "WARN  pkg") {
			t.Errorf("%s: exit %d\n%s", name, code, out)
		}
	}
}

// TestTimingCompareHoldsUnnamedTestsToTheFlatCeiling pins that the budget's flat
// ceiling, not the default, is what an unnamed test is held to.
func TestTimingCompareHoldsUnnamedTestsToTheFlatCeiling(t *testing.T) {
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestUnnamed\t4.00\n"
	code, out := runTimingCompareFixture(t, measured, `{"perTestCeilingSeconds":10,"packages":{"pkg":100}}`, "--check", "--strict")
	if code != 0 || strings.Contains(out, "WARN") {
		t.Errorf("a 4s test under a 10s flat ceiling: exit %d\n%s", code, out)
	}
	code, out = runTimingCompareFixture(t, measured, `{"perTestCeilingSeconds":3,"packages":{"pkg":100}}`, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "WARN  pkg: test TestUnnamed") {
		t.Errorf("a 4s test over a 3s flat ceiling: exit %d\n%s", code, out)
	}
	code, out = runTimingCompareFixture(t, "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestUnnamed\t2.50\n", `{"packages":{"pkg":100}}`, "--check", "--strict")
	if code != 0 || !strings.Contains(out, "WARN  pkg: test TestUnnamed") {
		t.Errorf("a 2.5s test with no flat ceiling named: exit %d\n%s", code, out)
	}
}

// TestTimingCompareAddsUpTheRowsOfOnePackage pins that a package's rows add up,
// within a file and across the files of a split measurement, for both its CPU and
// its wall seconds: the failure names the total.
func TestTimingCompareAddsUpTheRowsOfOnePackage(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"pkg":10},"wallPackages":{"pkg":5}}`
	const rows = "SUM\tpkg\t10\nCPU\tpkg\t10\n"
	for name, parts := range map[string][]string{
		"within a file": {rows + rows},
		"across files":  {rows, rows},
	} {
		code, out := runTimingComparePartsFixture(t, parts, budget, "--check", "--strict")
		if code != 1 || !strings.Contains(out, "FAIL  pkg: 20.00s cpu") || !strings.Contains(out, "FAIL  pkg: 20.00s wall") {
			t.Errorf("%s: exit %d\n%s", name, code, out)
		}
	}
}

// TestTimingCompareTakesAPackagesCPURowFromAnyFile pins that a package's tests
// need a CPU row somewhere in the measurement, not in the file that holds their
// rows: a split lane's files each hold part of it.
func TestTimingCompareTakesAPackagesCPURowFromAnyFile(t *testing.T) {
	code, out := runTimingComparePartsFixture(t,
		[]string{"SUM\tpkg\t1\nTEST\tpkg\tTestX\t1\n", "CPU\tpkg\t1\n"},
		`{"metric":"package-cpu-seconds","packages":{"pkg":100}}`, "--check", "--strict")
	if code != 0 || strings.Contains(out, "BROKEN MEASUREMENT") {
		t.Fatalf("a CPU row in another file: exit %d\n%s", code, out)
	}
}

// TestTimingCompareBlessRecordsEachMeasuredNumber pins what a bless writes for
// a measurement: numbers round to two decimals, the frontend row keeps its own
// number while a Go package floors, and a package the file lists twice is written
// once.
func TestTimingCompareBlessRecordsEachMeasuredNumber(t *testing.T) {
	_, _, after := runTimingCompareFixtureKeepingBudget(t,
		[]string{"SUM\tpkg\t3.14159\nCPU\tpkg\t3.14159\nSUM\tweb\t0.50\nSUM\tdup\t5\nCPU\tdup\t5\n"},
		`{"packages":{"dup":1,"dup":2}}`, "--bless")
	for _, want := range []string{`"pkg": 3.14,`, `"web": 0.5`} {
		if !strings.Contains(after, want) {
			t.Errorf("the blessed budget lacks %s:\n%s", want, after)
		}
	}
	if got := strings.Count(after, `"dup"`); got != 2 { // once under packages, once under wallPackages
		t.Errorf("a package listed twice was written %d times, want once per map:\n%s", got, after)
	}
}

// TestTimingCompareZeroBudgetsAreAnInfiniteRatio pins a recorded budget of zero:
// any measured seconds exceed it, and a measurement of zero does not.
func TestTimingCompareZeroBudgetsAreAnInfiniteRatio(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"pkg":0}}`
	if code, out := runTimingCompareFixture(t, "SUM\tpkg\t1\nCPU\tpkg\t1\n", budget, "--check", "--strict"); code != 1 || !strings.Contains(out, "FAIL  pkg") {
		t.Errorf("1s against a zero budget: exit %d\n%s", code, out)
	}
	if code, out := runTimingCompareFixture(t, "SUM\tpkg\t0\nCPU\tpkg\t0\n", budget, "--check", "--strict"); code != 0 || strings.Contains(out, "WARN") || strings.Contains(out, "FAIL") {
		t.Errorf("0s against a zero budget: exit %d\n%s", code, out)
	}
}

// TestTimingCompareStrictNeedsCheck pins that --strict only changes what --check
// enforces: a bare run reports a failure verdict and exits 0.
func TestTimingCompareStrictNeedsCheck(t *testing.T) {
	const measured = "SUM\tmod\t10.00\nCPU\tmod\t10.00\n"
	const budget = `{"metric":"package-cpu-seconds","packages":{"mod":1}}`
	code, out := runTimingCompareFixture(t, measured, budget, "--strict")
	if code != 0 || !strings.Contains(out, "FAIL  mod") {
		t.Fatalf("--strict without --check: exit %d\n%s", code, out)
	}
}

// TestTimingCompareFailsWhenItCannotReportTheVerdict pins that a verdict that
// cannot be written is not a pass.
func TestTimingCompareFailsWhenItCannotReportTheVerdict(t *testing.T) {
	dir := t.TempDir()
	measured := filepath.Join(dir, "measured.tsv")
	budget := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(measured, []byte("SUM\tpkg\t1\nCPU\tpkg\t1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(budget, []byte(`{"metric":"package-cpu-seconds","packages":{"pkg":10}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := runTimingCompare([]string{"--measured", measured, "--budget", budget, "--check", "--strict"}, failingWriter{}, &bytes.Buffer{}); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
}

// TestRunnerRatiosSlowdown pins the median a runner's other packages give: the
// package's own ratio stays out, an even count averages the middle two, a median
// under 1 is 1, and fewer than three others hold the plain limits.
func TestRunnerRatiosSlowdown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ratios runnerRatios
		pkg    string
		want   float64
	}{
		{"odd count", runnerRatios{"a": 1.2, "b": 3, "c": 2}, "", 2},
		{"even count averages the middle two", runnerRatios{"a": 1.2, "b": 1.4, "c": 2, "d": 3}, "", 1.7},
		{"below one is one", runnerRatios{"a": 0.5, "b": 0.6, "c": 0.7}, "", 1},
		{"even count below one is one", runnerRatios{"a": 0.5, "b": 0.5, "c": 0.6, "d": 0.7}, "", 1},
		{"own ratio stays out", runnerRatios{"a": 9, "b": 1.5, "c": 2, "d": 3}, "a", 2},
		{"fewer than three others", runnerRatios{"a": 9, "b": 2, "c": 2}, "a", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ratios.slowdown(tc.pkg); got != tc.want {
				t.Fatalf("slowdown(%q) = %v, want %v", tc.pkg, got, tc.want)
			}
		})
	}
}

// TestTimingCompareJudgesATestByTheOtherPackagesOfItsRunner pins that a named
// ceiling is scaled by the speed of the other packages, as a package's own limit
// is: a package that got dearer does not raise its own tests' ceilings.
func TestTimingCompareJudgesATestByTheOtherPackagesOfItsRunner(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","perTestCeiling":{"TestClassed":20},` +
		`"wallPackages":{"a":10,"b":10,"c":10,"d":10,"e":10}}`
	const measured = "SUM\ta\t60\nSUM\tb\t20\nSUM\tc\t10\nSUM\td\t10\nSUM\te\t20\n" +
		"CPU\ta\t1\nTEST\ta\tTestClassed\t35\n"
	code, out := runTimingCompareFixture(t, measured, budget, "--check", "--strict")
	if code != 1 || !strings.Contains(out, "FAIL  a: test TestClassed") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}
