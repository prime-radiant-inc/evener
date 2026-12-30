package evener_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// timingBudgetScript is the runner under test.
const timingBudgetScript = "scripts/gate/test-timing-budget.sh"

// timingEvenerDevBin is built once for the package run when the first test
// drives the runner. The script now asks evener-dev for its verdict, so
// rebuilding the binary for every fixture run would dominate these tests.
var (
	timingBinOnce sync.Once
	timingBinDir  string
	errTimingBin  error
)

func TestMain(m *testing.M) {
	// The suite runs scripts and reads fixtures relative to the repository root.
	if err := os.Chdir("../.."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if timingBinDir != "" {
		_ = os.RemoveAll(timingBinDir)
	}
	os.Exit(code)
}

func timingEvenerDevBin(t *testing.T) string {
	t.Helper()
	timingBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "evener-timing-test-")
		if err != nil {
			errTimingBin = err
			return
		}
		timingBinDir = dir
		bin := filepath.Join(dir, "evener-dev")
		build := exec.Command("go", "build", "-o", bin, "./cmd/evener-dev/gatebin")
		build.Env = append(os.Environ(), "GOFLAGS=", "GOENV=off")
		if out, err := build.CombinedOutput(); err != nil {
			errTimingBin = fmt.Errorf("building evener-dev for the timing tests: %w\n%s", err, out)
		}
	})
	if errTimingBin != nil {
		t.Fatal(errTimingBin)
	}
	return filepath.Join(timingBinDir, "evener-dev")
}

// timingScriptEnv is the runner's isolated environment plus the binary built
// once for this package run.
func timingScriptEnv(t *testing.T, tmpDir string, extra ...string) []string {
	t.Helper()
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C",
		"EVENER_DEV_BIN=" + timingEvenerDevBin(t),
	}
	if tmpDir != "" {
		env = append(env, "TMPDIR="+tmpDir)
	}
	return append(env, extra...)
}

// runTimingBudgetCompare drives the runner's comparison half under the CI-strict
// policy through the --measured fixture seam: the fixture IS the measurement the
// comparator reads, so no go test or vitest run is involved and no toolchain is
// faked (docs/developing-evener/testing.md's ban on PATH stubs).
func runTimingBudgetCompare(t *testing.T, measured, budget string) (string, error) {
	t.Helper()
	return runTimingBudgetScript(t, measured, budget, []string{"--check", "--strict"}, nil)
}

// runTimingBudgetScript drives the comparison over --measured fixtures with the
// given extra flags and environment. The fixture IS the measurement the
// comparator reads, so no go test or vitest run is involved and no toolchain is
// faked (docs/developing-evener/testing.md's ban on PATH stubs).
func runTimingBudgetScript(t *testing.T, measured, budget string, flags, extraEnv []string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	measuredPath := filepath.Join(dir, "measured.tsv")
	writeAuditScriptFixture(t, measuredPath, measured)
	budgetPath := filepath.Join(dir, "budget.json")
	writeAuditScriptFixture(t, budgetPath, budget)
	return runTimingBudgetFixture(t, measuredPath, budgetPath, dir, flags, extraEnv)
}

// runTimingBudgetFixture runs the runner against explicit on-disk fixture paths
// with the given extra flags and environment. The caller writes the fixtures, so
// budgetPath may name a file that does not exist — that is how the missing-file
// warn state is exercised — and measuredPath and budgetPath may be asserted in
// the output. dir receives the runner's scratch (dir/tmp).
func runTimingBudgetFixture(t *testing.T, measuredPath, budgetPath, dir string, flags, extraEnv []string) (string, error) {
	t.Helper()
	tmpDir := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", tmpDir, err)
	}
	args := append([]string{timingBudgetScript,
		"--measured", measuredPath, "--budget", budgetPath, "--no-web"}, flags...)
	cmd := exec.Command("bash", args...)
	cmd.Env = timingScriptEnv(t, tmpDir, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The comparator's verdicts are tested in process (cmd/evener-dev); the tests in
// this file cover what only the script does: assembling the comparator's flags
// from its own, the measurement producers, and the scripts it sources.

// TestTimingBudgetScriptForwardsCheckAndStrict pins the script's flag handling
// on a run over budget: --check --strict exits nonzero with the verdict,
// --check alone prints the same verdict and exits 0 outside CI, and --local
// overrides CI=1 to keep the run warn-only (how merge_group avoids evicting
// bystanders on load spikes while still failing on broken measurements).
func TestTimingBudgetScriptForwardsCheckAndStrict(t *testing.T) {
	measured := "SUM\texample.com/mod\t10.00\nCPU\texample.com/mod\t10.00\n"
	budget := `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,"packages":{"example.com/mod":1}}`

	out, err := runTimingBudgetCompare(t, measured, budget)
	if err == nil {
		t.Fatalf("a CPU budget over 1.5x must fail under --strict:\n%s", out)
	}
	if !strings.Contains(out, "FAIL  example.com/mod") {
		t.Fatalf("no FAIL for a CPU budget over 1.5x:\n%s", out)
	}
	out, err = runTimingBudgetScript(t, measured, budget, []string{"--check"}, nil)
	if err != nil || !strings.Contains(out, "FAIL  example.com/mod") {
		t.Fatalf("--check alone must report the verdict and exit 0: %v\n%s", err, out)
	}
	out, err = runTimingBudgetScript(t, measured, budget, []string{"--check", "--local"}, []string{"CI=1"})
	if err != nil || !strings.Contains(out, "FAIL  example.com/mod") {
		t.Fatalf("--check --local under CI=1 must report the verdict and exit 0: %v\n%s", err, out)
	}
	// A broken measurement (missing CPU row for a Go package that ran tests)
	// still fails under --check --local even with CI=1.
	broken := "SUM\texample.com/mod\t1.00\nTEST\texample.com/mod\tTestA\t0.10\n"
	if out, err = runTimingBudgetScript(t, broken, budget, []string{"--check", "--local"}, []string{"CI=1"}); err == nil {
		t.Fatalf("broken measurement must fail under --check --local:\n%s", out)
	}
}

// TestTimingBudgetScriptPassesARunWithinBudget pins the pass path through the
// script: a run within its budget exits 0 under the strict policy.
func TestTimingBudgetScriptPassesARunWithinBudget(t *testing.T) {
	measured := "SUM\texample.com/mod\t5.00\nCPU\texample.com/mod\t5.00\n"
	budget := `{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,"packages":{"example.com/mod":10}}`
	if out, err := runTimingBudgetCompare(t, measured, budget); err != nil {
		t.Fatalf("a run within budget must pass the strict check: %v\n%s", err, out)
	}
}

// TestTimingParseHelperEmitsTheRatchetsRows covers the glue the other tests do
// not: test-timing-budget.sh reaches the parser through `go run
// ./cmd/evener-dev/gatebin dev timing-parse`. A renamed subcommand, a changed flag,
// or a wrong binary path would otherwise only surface when the gate ran, so
// this drives the same command over a fixture stream — a data seam, not a faked
// toolchain — and asserts the rows the ratchet reads.
func TestTimingParseHelperEmitsTheRatchetsRows(t *testing.T) {
	dir := t.TempDir()
	stream := filepath.Join(dir, "stream.jsonl")
	writeAuditScriptFixture(t, stream, `{"Action":"pass","Package":"example.com/mod","Test":"TestA","Elapsed":0.3}`+"\n"+
		`{"Action":"pass","Package":"example.com/mod","Elapsed":0.45}`+"\n")
	pkgs := filepath.Join(dir, "packages")
	writeAuditScriptFixture(t, pkgs, "example.com/mod\n")
	cmd := exec.Command("go", "run", "./cmd/evener-dev/gatebin", "dev", "timing-parse",
		"--json", stream, "--packages", pkgs)
	// Isolate the toolchain, as the other Go-invoking tests do and as the
	// script itself does (`GOFLAGS= go run`): a developer's persisted
	// `go env -w GOFLAGS=...` would otherwise fail this nested `go run`.
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOENV=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("timing-parse helper failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"TEST\texample.com/mod\tTestA\t0.3",
		"SUM\texample.com/mod\t0.45",
	} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("helper output missing %q:\n%s", want, out)
		}
	}
}

// runBless writes budgetJSON to a fresh budget file, runs the real runner's
// bless path over it with extra flags and returns the budget it wrote, failing
// the test if the bless did not succeed. The caller names a module list that
// matches nothing, so no producer runs: the bless only rewrites and preserves
// entries, with no test suite to wait on and nothing faked.
func runBless(t *testing.T, budgetJSON string, args ...string) string {
	t.Helper()
	dir := t.TempDir()
	budget := filepath.Join(dir, "budget.json")
	writeAuditScriptFixture(t, budget, budgetJSON)
	tmpDir := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", tmpDir, err)
	}
	cmd := exec.Command("bash", append([]string{
		timingBudgetScript, "--budget", budget, "--no-web", "--bless",
	}, args...)...)
	cmd.Env = timingScriptEnv(t, tmpDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bless failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(budget)
	if err != nil {
		t.Fatalf("read blessed budget: %v", err)
	}
	return string(got)
}

// TestTimingBudgetBlessKeepsTheMetricMarker pins the marker rule for a narrowed
// bless. A file already blessed under the current metric keeps its marker when
// a run refreshes only part of it: the preserved entries are still in its
// units, so enforcement stays safe, and dropping the marker would silently
// disable the ratchet.
func TestTimingBudgetBlessKeepsTheMetricMarker(t *testing.T) {
	got := runBless(t,
		`{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,"packages":{"example.com/other":1}}`,
		"--modules", "no-such-module")
	if !strings.Contains(got, `"metric": "package-cpu-seconds"`) {
		t.Fatalf("a narrowed bless of an already-marked file dropped the marker:\n%s", got)
	}
	if !strings.Contains(got, `"example.com/other": 1`) {
		t.Fatalf("the preserved, unmeasured entry was not kept:\n%s", got)
	}
}

// blessFixtureModule blesses an empty budget from a real measurement of the
// fixture module, whose tests run under test-cpu-exec through the same go test
// the ratchet's own pass runs, burning burn of CPU, and returns the fixture
// package's CPU and wall budgets.
func blessFixtureModule(t *testing.T, burn string) (cpu, wall float64) {
	t.Helper()
	budget := filepath.Join(t.TempDir(), "budget.json")
	writeAuditScriptFixture(t, budget, `{"perTestCeilingSeconds":3,"packages":{}}`)
	cmd := exec.Command("bash", timingBudgetScript, "--budget", budget, "--no-web", "--bless",
		"--modules", "cmd/evener-dev/testdata/shardfixture")
	cmd.Env = append(os.Environ(), "EVENER_DEV_BIN="+timingEvenerDevBin(t), "GOWORK=off", "GOFLAGS=", "SHARD_FIXTURE_BURN="+burn)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bless over the fixture module: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(budget)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Packages     map[string]float64 `json:"packages"`
		WallPackages map[string]float64 `json:"wallPackages"` //nolint:tagliatelle // testing-budget.json's key
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("parse blessed budget: %v\n%s", err, raw)
	}
	cpu, okCPU := got.Packages["shardfixture"]
	wall, okWall := got.WallPackages["shardfixture"]
	if !okCPU || !okWall {
		t.Fatalf("the bless did not record both budgets:\n%s", raw)
	}
	return cpu, wall
}

// A bless records each package's CPU as its budget and its wall time as its
// backstop budget.
func TestTimingBudgetBlessRecordsCPUAndWallBudgets(t *testing.T) {
	if cpu, _ := blessFixtureModule(t, "2500ms"); cpu < 2.5 {
		t.Fatalf("CPU budget = %v, want at least the 2.5s the fixture burned", cpu)
	}
}

// A bless floors every Go package's budgets at 2s: a sub-second package's next
// run would otherwise trip the ratio on noise, and a budget rounded to zero
// would read any later measurement as an infinite ratio.
func TestTimingBudgetBlessFloorsGoBudgetsAtTwoSeconds(t *testing.T) {
	if cpu, wall := blessFixtureModule(t, "0s"); cpu != 2 || wall != 2 {
		t.Fatalf("budgets of a sub-second package = %v cpu, %v wall, want both floored at 2", cpu, wall)
	}
}

// The -exec value the producers pass must survive go's own splitting of it
// when the evener-dev path holds a space, as a scratch directory under a
// TMPDIR with a space does: the package's stream still carries its CPU line.
func TestTimingGoTestExecSurvivesASpaceInThePath(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "dir with space", "evener-dev")
	build := exec.Command("go", "build", "-o", bin, "./cmd/evener-dev/gatebin")
	build.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building evener-dev: %v\n%s", err, out)
	}
	cmd := exec.Command("bash", "-c", `. scripts/lib/timing-tsv-lib.sh && cd cmd/evener-dev/testdata/shardfixture && `+
		`go test -json -count=1 -run '^TestFixtureDelta$' -exec "$(timing_go_test_exec)" .`)
	cmd.Env = append(os.Environ(), "EVENER_DEV_BIN="+bin, "GOWORK=off", "GOFLAGS=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test under the exec value: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "evener-test-cpu-seconds") {
		t.Fatalf("the package's stream carries no CPU line:\n%s", out)
	}
}

// TestTimingBudgetFailsWhenTheMeasuredFileIsMissing pins the gate's fail-loud
// contract for issue #144. Once the ratchet reads durations from the gate's own
// run, a run that produced no duration file must stop the gate, not compare an
// empty measurement and pass: a missing file silently treated as "nothing over
// budget" would turn the whole ratchet into a no-op the moment it is wired in.
// The exit status is the assertion — what fails here is that the check stops.
func TestTimingBudgetFailsWhenTheMeasuredFileIsMissing(t *testing.T) {
	dir := t.TempDir()
	budget := filepath.Join(dir, "budget.json")
	writeAuditScriptFixture(t, budget,
		`{"metric":"package-cpu-seconds","perTestCeilingSeconds":3,"packages":{"example.com/mod":1}}`)
	tmpDir := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", tmpDir, err)
	}
	missing := filepath.Join(dir, "no-such-measured.tsv")
	cmd := exec.Command("bash", timingBudgetScript,
		"--measured", missing, "--budget", budget, "--no-web", "--check", "--strict")
	cmd.Env = timingScriptEnv(t, tmpDir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("a missing measured file must fail --check, not pass silently:\n%s", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("exit = %v, want exit status 1:\n%s", err, out)
	}
}

// TestTimingBudgetFailsABlessedCeilingBreachUnderTheCIEnvOnly pins the CI-shaped
// enforcement path the other tests do not: strictness comes from $CI being set,
// with no --strict flag at all (the way the gate's own lanes call it).
func TestTimingBudgetFailsABlessedCeilingBreachUnderTheCIEnvOnly(t *testing.T) {
	measured := "SUM\tpkg\t0.10\nCPU\tpkg\t0.10\nTEST\tpkg\tTestClassed\t31.00\n"
	budget := `{"perTestCeilingSeconds":3,` +
		`"perTestCeiling":{"TestClassed":30},` +
		`"packages":{"pkg":100}}`
	out, err := runTimingBudgetScript(t, measured, budget, []string{"--check"}, []string{"CI=1"})
	if err == nil {
		t.Fatalf("$CI set with no --strict must enforce a blessed-class breach:\n%s", out)
	}
}

// TestTimingBudgetScriptForwardsEveryMeasuredFile pins that each --measured file
// reaches the comparator as one runner's rows: package split's CPU adds up over
// the two files and is held to its budget, while the first file's slow
// packages are judged by that file's own rows.
func TestTimingBudgetScriptForwardsEveryMeasuredFile(t *testing.T) {
	const budget = `{"metric":"package-cpu-seconds","packages":{"a":10,"b":10,"c":10,"d":10,"split":10}}`
	dir := t.TempDir()
	slow := filepath.Join(dir, "slow.tsv")
	writeAuditScriptFixture(t, slow, "CPU\ta\t20\nCPU\tb\t20\nCPU\tc\t20\nCPU\td\t20\nCPU\tsplit\t10\n")
	other := filepath.Join(dir, "other.tsv")
	writeAuditScriptFixture(t, other, "CPU\tsplit\t11\n")
	budgetPath := filepath.Join(dir, "budget.json")
	writeAuditScriptFixture(t, budgetPath, budget)
	out, err := runTimingBudgetFixture(t, slow, budgetPath, dir, []string{"--measured", other, "--check", "--strict"}, nil)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(out, "FAIL  split") {
		t.Fatalf("split's two files must add up to 21s against a 10s budget: %v\n%s", err, out)
	}
}

// TestTimingBudgetScriptRefusesToBlessAReplay pins that --bless refuses
// --measured: a replayed measurement vouches for no package completeness, so
// the budget is left alone.
func TestTimingBudgetScriptRefusesToBlessAReplay(t *testing.T) {
	dir := t.TempDir()
	measured := filepath.Join(dir, "measured.tsv")
	writeAuditScriptFixture(t, measured, "SUM\tpkg\t1.00\nCPU\tpkg\t1.00\n")
	budgetPath := filepath.Join(dir, "budget.json")
	const original = `{"packages":{"pkg":1}}`
	writeAuditScriptFixture(t, budgetPath, original)
	out, err := runTimingBudgetFixture(t, measured, budgetPath, dir, []string{"--bless"}, nil)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("--bless with --measured must exit 2: %v\n%s", err, out)
	}
	got, readErr := os.ReadFile(budgetPath)
	if readErr != nil || string(got) != original {
		t.Fatalf("a refused bless changed the budget: %v\n%s", readErr, got)
	}
}

// TestCheckedInTimingBudgetEnforcesPackageRatios guards the ratchet against
// silently disarming: the checked-in budget must carry the CPU metric
// marker, so a package far over its recorded budget fails under --strict
// instead of downgrading to a stale-units warning.
func TestCheckedInTimingBudgetEnforcesPackageRatios(t *testing.T) {
	dir := t.TempDir()
	measured := filepath.Join(dir, "measured.tsv")
	const pkg = "primeradiant.com/evener/agent"
	writeAuditScriptFixture(t, measured, "SUM\t"+pkg+"\t100000.00\nCPU\t"+pkg+"\t100000.00\n")
	out, err := runTimingBudgetFixture(t, measured, "testing-budget.json", dir, []string{"--check", "--strict"}, nil)
	if err == nil {
		t.Fatalf("a package far over its checked-in budget must fail the strict check:\n%s", out)
	}
	if !strings.Contains(out, "FAIL  "+pkg) {
		t.Fatalf("the over-budget package was not reported as a FAIL:\n%s", out)
	}
}

// TestCheckedInTimingBudgetAcceptsHealthyWebMeasurement pairs with the test
// above: with the ratios armed, the "web" row must be a CI-class number, so a
// healthy frontend measurement (the slowest seen was 547.26s) passes.
func TestCheckedInTimingBudgetAcceptsHealthyWebMeasurement(t *testing.T) {
	dir := t.TempDir()
	measured := filepath.Join(dir, "measured.tsv")
	writeAuditScriptFixture(t, measured, "SUM\tweb\t547.26\n")
	out, err := runTimingBudgetFixture(t, measured, "testing-budget.json", dir, []string{"--check", "--strict"}, nil)
	if err != nil {
		t.Fatalf("a healthy CI web measurement must pass the strict check:\n%s", out)
	}
}

// TestTimingTSVLibParsesFromAnyDirectoryWithoutRepoRoot pins the way CI's
// timing-budget job uses the lib: sourced in a bare step by a relative path, with
// no repo_root set and a report path relative to the caller's directory, after
// the caller has changed directory. The lib must find its own checkout and read
// the report where the caller meant it.
func TestTimingTSVLibParsesFromAnyDirectoryWithoutRepoRoot(t *testing.T) {
	work := t.TempDir()
	writeAuditScriptFixture(t, filepath.Join(work, "vitest.json"), `{"testResults":[{"assertionResults":[{"fullName":"a b","duration":1500}]}]}`)
	cmd := exec.Command("bash", "-c", `. scripts/lib/timing-tsv-lib.sh && cd "$WORK" && vitest_json_to_tsv vitest.json`)
	cmd.Env = append(os.Environ(), "WORK="+work, "repo_root=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("vitest_json_to_tsv without repo_root: %v\n%s", err, out)
	}
	if want := "SUM\tweb\t1.5\n"; !strings.Contains(string(out), want) {
		t.Fatalf("rows = %q, want the web SUM row %q", out, want)
	}
}
