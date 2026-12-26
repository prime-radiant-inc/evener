package evener_test

import (
	"cmp"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	coverageTestHead = "package broken\n\nimport \"testing\"\n\n"
	// The untested package stays in app's denominator and the dev tool stays
	// out of it. lib gets one statement from app's test, one from its own and
	// one more from its fuzz seed.
	coverageAppRow = "app 1 2 50.0% 50.0%"
	coverageLibRow = "lib 2 4 50.0% 75.0%"
)

// writeCoverageWorkspace writes a small workspace of two modules: app's tests
// reach lib, and lib has tests of its own, so lib's area needs both modules'
// runs and app's area needs only app's. Each function is one statement.
func writeCoverageWorkspace(t *testing.T, add map[string]string) string {
	t.Helper()
	files := map[string]string{
		"areas.txt": "app example.test/app\nlib example.test/lib\n- example.test/app/devtool  # dev tool\n",
		"go.work":   "go 1.27.0\n\nuse (\n\t./app\n\t./lib\n)\n",
		"app/go.mod": "module example.test/app\n\ngo 1.27.0\n\nrequire example.test/lib v0.0.0\n\n" +
			"replace example.test/lib => ../lib\n",
		"app/used/v.go": "package used\n\nimport \"example.test/lib\"\n\nfunc V() int { return lib.FromApp() }\n",
		"app/used/v_test.go": "package used\n\nimport \"testing\"\n\n" +
			"func TestV(t *testing.T) { V() }\n",
		"app/untested/v.go": "package untested\n\nfunc V() int { return 1 }\n",
		"app/devtool/v.go":  "package devtool\n\nfunc V() int { return 1 }\n",
		"lib/go.mod":        "module example.test/lib\n\ngo 1.27.0\n",
		"lib/v.go": "package lib\n\nfunc FromApp() int { return 1 }\n\nfunc FromLib() int { return 1 }\n\n" +
			"func FromFuzz() int { return 1 }\n\nfunc Never() int { return 1 }\n",
		"lib/v_test.go": "package lib\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
			"func TestV(t *testing.T) {\n\tFromLib()\n\tif os.Getenv(\"BREAK_LIB\") != \"\" {\n\t\tt.Fail()\n\t}\n}\n\n" +
			"func FuzzV(f *testing.F) {\n\tf.Add(1)\n\tf.Fuzz(func(t *testing.T, _ int) { FromFuzz() })\n}\n",
	}
	maps.Copy(files, add)
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// runCoverageScript runs the real coverage-floor.sh, and so the real go
// toolchain, on the modules of a workspace from writeCoverageWorkspace, with env
// added to its environment.
func runCoverageScript(t *testing.T, root string, modules, env []string, args ...string) (string, error) {
	t.Helper()
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(repo, root)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, module := range modules {
		paths = append(paths, rel+"/"+module)
	}
	cmd := exec.Command("bash", append([]string{
		"scripts/coverage/coverage-floor.sh",
		"--areas-file", filepath.Join(root, "areas.txt"),
		"--modules", strings.Join(paths, " "),
		"--area", "app lib",
	}, args...)...)
	// The fixture is its own workspace, so a GOWORK inherited from a gate must
	// not replace it. The scratch a failed run keeps on purpose goes away with
	// the test.
	cmd.Env = append(append(os.Environ(), "GOWORK=", "TMPDIR="+t.TempDir()), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// checkCoverageRow checks area's row in a report: want, or for "" a row that
// carries no percentage.
func checkCoverageRow(t *testing.T, report, area, want string) {
	t.Helper()
	var row string
	for line := range strings.Lines(report) {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == area {
			row = strings.Join(fields, " ")
		}
	}
	if row == "" || !strings.HasPrefix(row, want) || (want == "" && strings.Contains(row, "%")) {
		t.Errorf("%s row %q, want %q; report:\n%s", area, row, want, report)
	}
}

func TestCoverageReportCountsAreasOverCompleteRuns(t *testing.T) {
	t.Parallel()
	broken := func(module, testFile string) map[string]string {
		return map[string]string{
			module + "/broken/v.go":      "package broken\n\nfunc V() int { return 1 }\n",
			module + "/broken/v_test.go": testFile,
		}
	}
	for _, tc := range []struct {
		name string
		add  map[string]string
		// timeout is the per-package go test timeout; "" means one no healthy
		// package reaches.
		timeout string
		// app and lib are the expected rows, as checkCoverageRow takes them.
		app, lib string
	}{
		{name: "complete", app: coverageAppRow, lib: coverageLibRow},
		{name: "failing test", add: broken("app", coverageTestHead+"func TestV(t *testing.T) { t.Fatal(V()) }\n")},
		{name: "panic", add: broken("app", coverageTestHead+"func TestV(t *testing.T) { panic(V()) }\n")},
		{name: "timeout", add: broken("app", coverageTestHead+"func TestV(t *testing.T) { select {} }\n"), timeout: "1s"},
		{name: "does not build", add: broken("app", coverageTestHead+"func TestV(t *testing.T) { undefined() }\n")},
		{name: "does not parse", add: broken("app", "not go\n")},
		{name: "exits zero without running", add: broken("app",
			"package broken\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n"+
				"func TestMain(m *testing.M) { os.Exit(0) }\n\nfunc TestV(t *testing.T) { V() }\n")},
		{name: "fails in the module only lib needs", app: coverageAppRow,
			add: broken("lib", coverageTestHead+"func TestV(t *testing.T) { t.Fatal(V()) }\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := writeCoverageWorkspace(t, tc.add)
			report, err := runCoverageScript(t, root, []string{"app", "lib"}, nil, "--timeout", cmp.Or(tc.timeout, "2m"))
			if complete := tc.app != "" && tc.lib != ""; complete != (err == nil) {
				t.Errorf("exit %v, want success only for a complete run", err)
			}
			checkCoverageRow(t, report, "app", tc.app)
			checkCoverageRow(t, report, "lib", tc.lib)
		})
	}
}

// TestCoverageReportGathersMeasurementsFromOneDirectory measures each module on
// its own, as separate CI jobs do, and reports the directory their results are
// gathered in: first with lib's results still missing, then with all of them,
// then with lib's replaced by a failed run and by a good one again.
func TestCoverageReportGathersMeasurementsFromOneDirectory(t *testing.T) {
	t.Parallel()
	root := writeCoverageWorkspace(t, nil)
	dir, statusLine := t.TempDir(), filepath.Join(t.TempDir(), "status")
	both := []string{"app", "lib"}
	const libComplete, libMissing = "app 50.0, lib 50.0\n", "app 50.0, lib n/a\n"
	for _, step := range []struct {
		measure string
		// env makes lib's test fail.
		env         []string
		lib, status string
	}{
		{measure: "app", status: libMissing},
		{measure: "lib", lib: coverageLibRow, status: libComplete},
		{measure: "lib", env: []string{"BREAK_LIB=1"}, status: libMissing},
		{measure: "lib", lib: coverageLibRow, status: libComplete},
	} {
		out, err := runCoverageScript(t, root, []string{step.measure}, step.env, "--measure", dir)
		if (step.env == nil) != (err == nil) {
			t.Fatalf("measuring %s with %q: %v\n%s", step.measure, step.env, err, out)
		}
		report, err := runCoverageScript(t, root, both, nil, "--report", dir, "--status-line", statusLine)
		if (step.lib != "") != (err == nil) {
			t.Errorf("after measuring %s: exit %v", step.measure, err)
		}
		checkCoverageRow(t, report, "app", coverageAppRow)
		checkCoverageRow(t, report, "lib", step.lib)
		status, err := os.ReadFile(statusLine)
		if err != nil {
			t.Fatal(err)
		}
		if string(status) != step.status {
			t.Errorf("after measuring %s: status line %q, want %q", step.measure, status, step.status)
		}
	}
}

// TestCoverageWorkflowPostsFailureStatusWhenAreasFail drives coverage.yml's
// report and status-posting steps over gathered measurements so any failed or
// missing area posts state=failure with the failed area count rather than a
// false-green state=success.
func TestCoverageWorkflowPostsFailureStatusWhenAreasFail(t *testing.T) {
	t.Parallel()
	jobs := readCacheWorkflow(t, ".github/workflows/coverage.yml")
	reportJob := jobs["report"]
	if !strings.Contains(reportJob.If, "always()") {
		t.Errorf("coverage.yml report job if = %q, want always() so failed measure jobs still post failure status", reportJob.If)
	}
	reportIdx := slices.IndexFunc(reportJob.Steps, func(s cacheWorkflowStep) bool { return s.ID == "report" })
	postIdx := slices.IndexFunc(reportJob.Steps, func(s cacheWorkflowStep) bool { return strings.Contains(s.Run, "statuses/$GITHUB_SHA") })
	if reportIdx < 0 || postIdx < 0 {
		t.Fatalf("coverage.yml report step = %d, post step = %d", reportIdx, postIdx)
	}
	if got, want := reportJob.Steps[postIdx].Env["MEASURE_RESULT"], "${{ needs.measure.result }}"; got != want {
		t.Errorf("post step MEASURE_RESULT = %q, want %q", got, want)
	}
	if got, want := reportJob.Steps[postIdx].Env["REPORT_EXIT"], "${{ steps.report.outputs.exit_code }}"; got != want {
		t.Errorf("post step REPORT_EXIT = %q, want %q", got, want)
	}

	root := writeCoverageWorkspace(t, nil)
	completeDir := t.TempDir()
	for _, mod := range []string{"app", "lib"} {
		if out, err := runCoverageScript(t, root, []string{mod}, nil, "--measure", completeDir); err != nil {
			t.Fatalf("measure %s: %v\n%s", mod, err, out)
		}
	}
	oneMissingDir := t.TempDir()
	if out, err := runCoverageScript(t, root, []string{"app"}, nil, "--measure", oneMissingDir); err != nil {
		t.Fatalf("measure app: %v\n%s", err, out)
	}
	bothMissingDir := t.TempDir()

	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(repo, root)
	if err != nil {
		t.Fatal(err)
	}
	extraFlags := "--areas-file " + filepath.Join(root, "areas.txt") +
		" --modules '" + rel + "/app " + rel + "/lib' --area 'app lib'"
	reportScript := strings.Replace(
		reportJob.Steps[reportIdx].Run,
		`scripts/coverage/coverage-floor.sh --report "$RUNNER_TEMP/coverage"`,
		`scripts/coverage/coverage-floor.sh `+extraFlags+` --report "$RUNNER_TEMP/coverage"`,
		1,
	)

	for _, tc := range []struct {
		name          string
		covDir        string
		measureResult string
		wantState     string
		wantCount     string
		forbidOne     bool
	}{
		{"all areas measured", completeDir, "success", "state=success", "", false},
		{"one area missing", oneMissingDir, "success", "state=failure", "1 ", false},
		{"two areas missing", bothMissingDir, "success", "state=failure", "2 ", false},
		{"measure job failed with zero unmeasured areas", completeDir, "failure", "state=failure", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runnerTemp := t.TempDir()
			if err := os.Symlink(tc.covDir, filepath.Join(runnerTemp, "coverage")); err != nil {
				t.Fatal(err)
			}
			ghOut := filepath.Join(runnerTemp, "out")
			summary := filepath.Join(runnerTemp, "summary")
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", reportScript)
			cmd.Env = append(os.Environ(), "GOWORK=", "RUNNER_TEMP="+runnerTemp, "GITHUB_OUTPUT="+ghOut, "GITHUB_STEP_SUMMARY="+summary)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("report step failed: %v\n%s", err, out)
			}
			outBytes, _ := os.ReadFile(ghOut)
			_, reportExit, _ := strings.Cut(strings.TrimSpace(string(outBytes)), "exit_code=")

			shim := t.TempDir()
			calls := filepath.Join(shim, "gh-calls")
			writeTestFile(t, filepath.Join(shim, "gh"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >\"$GH_CALLS\"\n"), 0o755)
			postCmd := exec.Command("bash", "-eo", "pipefail", "-c", reportJob.Steps[postIdx].Run)
			postCmd.Env = append(os.Environ(),
				"PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GH_CALLS="+calls,
				"RUNNER_TEMP="+runnerTemp,
				"MEASURE_RESULT="+tc.measureResult,
				"REPORT_EXIT="+reportExit,
				"GITHUB_REPOSITORY=o/r",
				"GITHUB_SHA=deadbeef",
				"RUN_URL=https://example.test/run/1",
			)
			if out, err := postCmd.CombinedOutput(); err != nil {
				t.Fatalf("post step failed: %v\n%s", err, out)
			}
			argsRaw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(argsRaw)), "\n")
			if !slices.Contains(args, tc.wantState) {
				t.Errorf("gh args = %q, missing %s", args, tc.wantState)
			}
			descIdx := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "description=") })
			if descIdx < 0 {
				t.Fatalf("gh args = %q, missing description", args)
			}
			desc := strings.TrimPrefix(args[descIdx], "description=")
			if len(desc) > 140 {
				t.Errorf("description length %d > 140: %q", len(desc), desc)
			}
			if tc.wantCount != "" && !strings.HasPrefix(desc, tc.wantCount) {
				t.Errorf("description = %q, want prefix %q", desc, tc.wantCount)
			}
			if tc.forbidOne && strings.HasPrefix(desc, "1 ") {
				t.Errorf("description = %q fabricates a 1-area count when 0 areas were unmeasured", desc)
			}
		})
	}
}
