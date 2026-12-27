package evener_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// These tests run each matrix cell's own step from ci.yml against a stand-in
// for what the step finally launches, so they see the cell's selection as CI
// makes it: the workflow's case statement, the make target and the toggles or
// arguments that reach the runner. Together a split lane's cells must select
// what the unsplit lane runs, each piece once. What the runner does with a
// selection is pinned beside the runner (gaterootshards_test.go,
// gatemodulerunner_test.go, cmd/evener-dev's shard and web-checks tests, and
// the frontend's check of vitest's shards).

// laneCell is one matrix cell of a job and the step in it that runs the gate.
type laneCell struct {
	name string
	step cacheWorkflowStep
	cell map[string]string
}

// laneCells lists the job's cells with the step whose script runs make target.
// A step only a main push runs fills caches and is not part of the gate.
func laneCells(t *testing.T, job, target string) []laneCell {
	t.Helper()
	workflowJob, ok := readCacheWorkflow(t, ".github/workflows/ci.yml")[job]
	if !ok {
		t.Fatalf("ci.yml has no %s job", job)
	}
	var cells []laneCell
	for _, cell := range matrixCells(workflowJob) {
		name := strings.Join(slices.Collect(maps.Values(cell)), ",")
		found := 0
		for _, step := range workflowJob.Steps {
			if strings.Contains(step.Run, "make "+target) && stepRunsInCell(step, cell) && !strings.Contains(step.If, "github.event_name == 'push'") {
				cells = append(cells, laneCell{name: name, step: step, cell: cell})
				found++
			}
		}
		if found != 1 {
			t.Fatalf("%s / %s has %d steps running make %s, want 1", job, name, found, target)
		}
	}
	return cells
}

// run executes the cell's step in dir, with the environment the workflow gives
// the step, and returns what it printed.
func (c laneCell) run(t *testing.T, dir string, env ...string) string {
	t.Helper()
	cmd := exec.Command("bash", "-e", "-c", expandMatrix(c.step.Run, c.cell))
	cmd.Dir = dir
	for name, value := range c.step.Env {
		env = append(env, name+"="+expandMatrix(value, c.cell))
	}
	cmd.Env = runnerEnv(t, append([]string{"MAKEFLAGS=", "MFLAGS="}, env...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", c.name, err, out)
	}
	return string(out)
}

// makefileFixture is a directory whose Makefile is the repository's, so a
// recipe's repository-relative script resolves to the fixture's stand-in.
func makefileFixture(t *testing.T) string {
	t.Helper()
	repo, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "Makefile"), []byte("include "+filepath.Join(repo, "Makefile")+"\n"), 0o644)
	return root
}

// moduleRun is what one cell asks run-module-tests.sh for: the flags it
// passes and the environment that selects the tests.
type moduleRun struct {
	cell  string
	flags string
	env   map[string]string
}

// moduleRuns runs every cell of the job against a module runner that records
// its arguments and environment.
func moduleRuns(t *testing.T, job, target string) []moduleRun {
	t.Helper()
	var runs []moduleRun
	for _, cell := range laneCells(t, job, target) {
		root := makefileFixture(t)
		writeTestFile(t, filepath.Join(root, moduleRunnerScript),
			[]byte("#!/bin/sh\nprintf 'flags=%s\\n' \"$*\" >\"$PWD/recorded\"\nenv >>\"$PWD/recorded\"\n"), 0o755)
		cell.run(t, root)
		data, err := os.ReadFile(filepath.Join(root, "recorded"))
		if err != nil {
			t.Fatalf("%s / %s never ran the module runner: %v", job, cell.name, err)
		}
		run := moduleRun{cell: cell.name, env: map[string]string{}}
		for line := range strings.Lines(string(data)) {
			name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
			run.env[name] = value
		}
		run.flags = run.env["flags"]
		runs = append(runs, run)
	}
	return runs
}

// partSet collects the k/m parts of one shard plan that several runs take.
type partSet struct {
	plan string
	run  []int
	of   int
}

func (p *partSet) add(t *testing.T, cell, plan, part string) {
	t.Helper()
	k, m, ok := strings.Cut(part, "/")
	index, err1 := strconv.Atoi(k)
	of, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil {
		t.Fatalf("%s runs part %q, want k/m", cell, part)
	}
	if p.of != 0 && (p.of != of || p.plan != plan) {
		t.Fatalf("%s runs part %s of plan %q, another cell a part of %d of plan %q; parts of different plans overlap or miss tests", cell, part, plan, p.of, p.plan)
	}
	p.plan, p.of = plan, of
	p.run = append(p.run, index)
}

func (p *partSet) requireWhole(t *testing.T, what string) {
	t.Helper()
	var want []int
	for k := 1; k <= p.of; k++ {
		want = append(want, k)
	}
	if got := slices.Sorted(slices.Values(p.run)); p.of == 0 || !slices.Equal(got, want) {
		t.Errorf("the cells run parts %v of %s, want each of %v once", got, what, want)
	}
}

// The root module's cells run every package of the module once, a sharded
// package either whole or as all the parts of one plan, and every cell runs
// them in the same mode.
func TestCIRootLanesRunEveryRootPackageOnce(t *testing.T) {
	packages := []string{
		"primeradiant.com/evener", "primeradiant.com/evener/cmd/evener", "primeradiant.com/evener/cmd/evener-hub",
		"primeradiant.com/evener/cmd/evener-hub/internal/hubcore", "primeradiant.com/evener/internal/plugins",
		"primeradiant.com/evener/internal/transcriptindex",
	}
	for _, lane := range []struct{ job, target, flags string }{
		{"race-root-parts", "test-race", "-race -short -count=1"},
		{"tests-parts", "test", "-short -count=1"},
	} {
		t.Run(lane.job, func(t *testing.T) {
			whole := map[string]int{}
			parts := map[string]*partSet{}
			modes := map[string]bool{}
			for _, run := range moduleRuns(t, lane.job, lane.target) {
				if run.env["MODULES"] != "." {
					continue
				}
				modes[strings.Join([]string{run.flags, "ROOT_FULL=" + run.env["ROOT_FULL"], "WEB=" + run.env["WEB"],
					"EVENER_GATE_KEEP_HUB_INTEGRATION=" + run.env["EVENER_GATE_KEEP_HUB_INTEGRATION"]}, " ")] = true
				if run.flags != lane.flags {
					t.Errorf("%s runs go test %s, want %s", run.cell, run.flags, lane.flags)
				}
				var env []string
				for name, value := range run.env {
					env = append(env, name+"="+value)
				}
				got, err := runRootShardsCase(t, env, "printf '%s\\n' "+strings.Join(packages, " ")+" | root_rest_packages\necho --\nroot_shard_runners")
				if err != nil {
					t.Fatalf("%s: %v\n%s", run.cell, err, got)
				}
				rest, sharded, _ := strings.Cut("\n"+got+"\n", "\n--\n")
				for pkg := range strings.FieldsSeq(rest) {
					whole[pkg]++
				}
				for line := range strings.Lines(sharded) {
					label, prefix, ok := strings.Cut(strings.TrimSpace(line), " ")
					if !ok {
						continue
					}
					pkg := map[string]string{"hub": packages[2], "cli": packages[1], "index": packages[5]}[label]
					part := run.env[prefix+"_SHARD_PART"]
					if part == "" {
						whole[pkg]++
						continue
					}
					if run.env[prefix+"_SHARD_NO_SURVEY"] != "1" {
						t.Errorf("%s packs its %s shards from its own survey, so its part need not fit the others'", run.cell, label)
					}
					if parts[pkg] == nil {
						parts[pkg] = &partSet{}
					}
					parts[pkg].add(t, run.cell, run.env[prefix+"_SHARD_COUNT"], part)
				}
			}
			for _, pkg := range packages {
				if split := parts[pkg]; split != nil {
					split.requireWhole(t, pkg)
					if whole[pkg] != 0 {
						t.Errorf("%s runs whole beside its parts", pkg)
					}
				} else if whole[pkg] != 1 {
					t.Errorf("%s runs %d times, want once", pkg, whole[pkg])
				}
			}
			if len(modes) != 1 {
				t.Errorf("the root cells run in different modes: %v", slices.Sorted(maps.Keys(modes)))
			}
		})
	}
}

// The cells outside the root module run every other module once: the agent
// module as all the parts of one shard plan plus its subpackages.
func TestCIModuleLanesRunEveryModuleOnce(t *testing.T) {
	want := slices.DeleteFunc(makeVariable(t, "GO_MODULES"), func(m string) bool { return m == "." })
	slices.Sort(want)
	for _, lane := range []struct{ job, target string }{
		{"race-module-shards", "test-race"},
		{"tests-parts", "test"},
	} {
		t.Run(lane.job, func(t *testing.T) {
			var modules []string
			agentParts := &partSet{}
			subpackages := 0
			for _, run := range moduleRuns(t, lane.job, lane.target) {
				if load := run.env["LOAD_AWARE_LOAD1"]; load != "0" {
					t.Errorf("%s sizes itself to load %q, so its own setup can cut it to one package at a time", run.cell, load)
				}
				switch {
				case run.env["MODULES"] == ".":
				case run.env["AGENT_SHARDS"] == "elsewhere":
					subpackages++
					modules = append(modules, slices.DeleteFunc(strings.Fields(run.env["MODULES"]), func(m string) bool { return m == "agent" })...)
				case run.env["MODULES"] == "agent" && run.env["AGENT_REST"] == "0":
					if run.env["AGENT_SHARD_NO_SURVEY"] != "1" {
						t.Errorf("%s packs its shards from its own survey, so its part need not fit the others'", run.cell)
					}
					agentParts.add(t, run.cell, run.env["AGENT_SHARD_COUNT"], run.env["AGENT_SHARD_PART"])
				default:
					modules = append(modules, strings.Fields(run.env["MODULES"])...)
				}
			}
			if agentParts.of != 0 {
				agentParts.requireWhole(t, "the agent package's shards")
				if subpackages != 1 {
					t.Errorf("%d cells run the agent module's subpackages, want 1", subpackages)
				}
				modules = append(modules, "agent")
			}
			slices.Sort(modules)
			if !slices.Equal(modules, want) {
				t.Errorf("the cells run modules %v, want %v, each once", modules, want)
			}
		})
	}
}

// makeRecipe is what the cell's make targets would run, recipe by recipe.
func makeRecipe(t *testing.T, cell laneCell) string {
	t.Helper()
	return cell.run(t, makefileFixture(t), "MAKEFLAGS=n")
}

// The web-unit cells run the frontend gate's parts: every shard of one vitest
// split and the checks beside them. `npm run test`, the unsplit check, is
// those same scripts.
func TestCIWebUnitLanesRunTheWholeGateOnce(t *testing.T) {
	shards := &partSet{}
	checks := 0
	for _, cell := range laneCells(t, "web-unit", "test-web") {
		match := regexp.MustCompile(`scripts/web/test-web\.sh (\S+)`).FindStringSubmatch(makeRecipe(t, cell))
		switch {
		case match == nil:
			t.Errorf("%s runs the whole gate", cell.name)
		case match[1] == "checks":
			checks++
		default:
			shards.add(t, cell.name, "vitest", match[1])
		}
	}
	shards.requireWhole(t, "the vitest suite")
	if checks != 1 {
		t.Errorf("%d cells run the checks, want 1", checks)
	}
	if got, want := npmRunScripts(t, "cmd/evener-hub/frontend", "test"), []string{"check-package-tests", "test:unit", "test:scripts"}; !slices.Equal(got, want) {
		t.Errorf("npm run test runs %v, want %v: the scripts web-checks splits between its parts", got, want)
	}
}

// npmRunScripts lists the scripts a package.json script runs, and fails when it
// runs anything else.
func npmRunScripts(t *testing.T, dir, script string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		t.Fatal(err)
	}
	body, ok := strings.CutPrefix(pkg.Scripts[script], "sh -c '")
	body, _, closed := strings.Cut(body, "'")
	if !ok || !closed {
		t.Fatalf("%s script %q is not one sh -c command", script, pkg.Scripts[script])
	}
	var names []string
	for command := range strings.SplitSeq(body, " && ") {
		fields := strings.Fields(strings.TrimPrefix(command, "npm run --silent "))
		if !strings.HasPrefix(command, "npm run --silent ") {
			t.Fatalf("%s script runs %q, which no part of the gate would run", script, command)
		}
		names = append(names, fields[0])
	}
	return names
}

// The static-build cells build the shipped binaries and every package, and vet
// the workspace for the host and for Windows, each once.
func TestCIStaticBuildLanesRunEachCheckOnce(t *testing.T) {
	job := readCacheWorkflow(t, ".github/workflows/ci.yml")["static-build"]
	ran := map[string]int{}
	for _, cell := range matrixCells(job) {
		for _, step := range job.Steps {
			if step.Run == "" || !stepRunsInCell(step, cell) || strings.Contains(step.If, "github.event_name == 'push'") {
				continue
			}
			for command := range strings.SplitSeq(strings.TrimSpace(step.Run), " && ") {
				ran[command]++
			}
		}
	}
	want := map[string]int{"make build": 1, "make build-go": 1, "make vet": 1, "GOOS=windows make vet": 1}
	if !maps.Equal(ran, want) {
		t.Errorf("the cells run %v, want %v", ran, want)
	}
	// make build writes the frontend the hub embeds, so a hub vetted after it
	// is not the one the vet cells look for in the cache.
	builds := slices.IndexFunc(job.Steps, func(step cacheWorkflowStep) bool { return strings.Contains(step.Run, "make build ") })
	vets := slices.IndexFunc(job.Steps, func(step cacheWorkflowStep) bool {
		return strings.Contains(step.Run, "make vet") && strings.Contains(step.If, "github.event_name == 'push'")
	})
	if vets < 0 || builds < 0 || vets > builds {
		t.Errorf("the cell saving the cache vets in step %d and builds the frontend in step %d; want the vets first", vets, builds)
	}
}

// The fuzz cells run every command of `make fuzz` once. Two of its commands take
// the modules to replay, so those count once per module.
func TestCIFuzzLanesRunTheWholeReplayOnce(t *testing.T) {
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Skipf("make is not on PATH: %v", err)
	}
	seedReplay := regexp.MustCompile(`^for m in (.*?); do (.*)$`)
	rapidReplay := regexp.MustCompile(`^(scripts/fuzz/rapid-replay\.sh) (.*)$`)
	// The workspace file's path is the directory make ran in.
	workspace := regexp.MustCompile(`GOWORK="[^"]*/go\.work"`)
	commands := func(recipe string) []string {
		var out []string
		for line := range strings.Lines(recipe) {
			line = workspace.ReplaceAllString(strings.TrimSpace(line), "GOWORK=go.work")
			modules, command := "", ""
			if m := seedReplay.FindStringSubmatch(line); m != nil {
				modules, command = m[1], m[2]
			} else if m := rapidReplay.FindStringSubmatch(line); m != nil {
				modules, command = m[2], m[1]
			} else if line != "" {
				out = append(out, line)
			}
			for module := range strings.FieldsSeq(modules) {
				out = append(out, module+": "+command)
			}
		}
		return out
	}
	want := commands(makeTargetsDryRun(t, makePath, "fuzz"))
	if modules := makeVariable(t, "FUZZ_GO_MODULES"); len(want) <= 2*len(modules) {
		t.Fatalf("make fuzz runs %q, want both replays of each of %v and the tagged tests", want, modules)
	}
	var got []string
	for _, cell := range laneCells(t, "fuzz-parts", "fuzz") {
		got = append(got, commands(makeRecipe(t, cell))...)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the cells run\n%q\nwant what the whole gate runs\n%q", got, want)
	}
}

// The tagged lint cells run every golangci-lint and vet invocation of the
// unsplit targets once. The golangci cells run each part of each sweep once,
// over the package patterns the unsplit target names;
// TestLintPartsHoldEveryPackageOnce holds the parts to the whole.
func TestCILintLanesRunTheWholeLintOnce(t *testing.T) {
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Skipf("make is not on PATH: %v", err)
	}
	// A recipe is one shell line, a list of commands under quiet_lint's wrapper.
	invocations := func(recipe string) []string {
		return regexp.MustCompile(`(?:GOOS=\w+ )?(?:go vet|scripts/(?:lib/golangci-lint-serial|gate/golangci-lint-scoped)\.sh) [^;)]*`).FindAllString(recipe, -1)
	}
	cellInvocations := func(job, target string) (runs []string) {
		for _, cell := range laneCells(t, job, target) {
			runs = append(runs, invocations(makeRecipe(t, cell))...)
		}
		slices.Sort(runs)
		return runs
	}

	var tagged []string
	for _, target := range []string{"lint-evenerfuzz", "lint-eval"} {
		tagged = append(tagged, invocations(makeTargetsDryRun(t, makePath, target))...)
	}
	slices.Sort(tagged)
	if got := cellInvocations("lint-tagged", "lint-evenerfuzz"); len(tagged) == 0 || !slices.Equal(got, tagged) {
		t.Errorf("the lint-tagged cells run\n%q\nwant what the whole lint runs\n%q", got, tagged)
	}

	const sweep, wire = "scripts/lib/golangci-lint-serial.sh ", "--config .golangci-appwire.yml "
	whole := invocations(makeTargetsDryRun(t, makePath, "lint-golangci"))
	if len(whole) != 3 || !strings.HasPrefix(whole[0], sweep) || !strings.HasPrefix(whole[1], sweep+wire) || !strings.HasPrefix(whole[2], "GOOS=darwin "+sweep) {
		t.Fatalf("the whole golangci lint runs %q, want the host, AppWire and darwin sweeps", whole)
	}
	host, appwire, darwin := whole[0][len(sweep):], whole[1][len(sweep+wire):], whole[2][len("GOOS=darwin "+sweep):]
	var parts []string
	for _, part := range []string{"agent", "hub", "rest"} {
		run := "scripts/gate/golangci-lint-scoped.sh part " + part
		parts = append(parts, fmt.Sprintf("%s %q %q", run, host, appwire), fmt.Sprintf(`GOOS=darwin %s %q ""`, run, darwin))
	}
	slices.Sort(parts)
	if got := cellInvocations("lint-golangci", "lint-golangci"); !slices.Equal(got, parts) {
		t.Errorf("the lint-golangci cells run\n%q\nwant every part of both sweeps\n%q", got, parts)
	}
}

// runTimingBudgetStep runs the timing-budget job's check over the rows files in
// dir, given the policy flag and the results of the lanes that measure.
func runTimingBudgetStep(t *testing.T, dir, webResult, policy string) (string, error) {
	t.Helper()
	job := readCacheWorkflow(t, ".github/workflows/ci.yml")["timing-budget"]
	index := slices.IndexFunc(job.Steps, func(step cacheWorkflowStep) bool { return step.Env["ROWS_DIR"] != "" })
	if index < 0 {
		t.Fatal("timing-budget has no step reading ROWS_DIR")
	}
	cmd := exec.Command("bash", "-e", "-c", job.Steps[index].Run)
	cmd.Env = timingScriptEnv(t, t.TempDir(), "CI=true", "BUDGET_POLICY="+policy, "ROWS_DIR="+dir, "WEB_RESULT="+webResult)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A package split over runners is held to its whole budget: each part's rows
// are within it, and only their sum shows the breach. The same holds for the
// frontend suite's reports, and a lane that ran without leaving its rows
// fails the check instead of leaving its tests out of the sum. The frontend's
// suite owes none when it was skipped. A slow runner scales the limits of what it measured itself,
// whatever the other parts' runners measured, and one part far slower than its
// peers still fails.
func TestTimingBudgetAddsUpTheRowsOfASplitLane(t *testing.T) {
	data, err := os.ReadFile("testing-budget.json")
	if err != nil {
		t.Fatal(err)
	}
	var budget struct {
		Packages     map[string]float64
		WallPackages map[string]float64
	}
	if err := json.Unmarshal(data, &budget); err != nil {
		t.Fatal(err)
	}
	row := func(pkg string, share float64) string {
		pkg = "primeradiant.com/evener" + pkg
		return fmt.Sprintf("SUM\t%s\t%f\nCPU\t%s\t%f\n", pkg, 1.0, pkg, share*budget.Packages[pkg])
	}
	hubPart := func(share float64) string { return row("/cmd/evener-hub", share) }
	agentPart := func(share float64) string { return row("/agent", share) }
	restPart := func(share, execenv float64) string {
		return row("/agent/execenv", execenv) + row("/agent/doctor", share) + row("/agent/sandbox", share) + row("/llm", 0.5*share) + row("/llm/registry", 0.8*share)
	}
	const (
		hub1, hub2     = "gate-timing-root-hub-1.tsv", "gate-timing-root-hub-2.tsv"
		rootRest       = "gate-timing-root-rest.tsv"
		agent1, agent2 = "gate-timing-agent-1.tsv", "gate-timing-agent-2.tsv"
		nonrootRest    = "gate-timing-nonroot-rest.tsv"
	)
	rootPackages := row("/server", 0.8) + row("/cmd/evener-dev", 0.8) + row("/cmd/evener-hub/internal/hostops", 0.8) + row("/cmd/evener-hub/internal/hubcore", 0.8)
	webPart := func(share float64) string {
		return fmt.Sprintf(`{"testResults":[{"name":"a.test.ts","assertionResults":[{"fullName":"a","status":"passed","duration":%f}]}]}`,
			share*budget.WallPackages["web"]*1000)
	}
	for _, tc := range []struct {
		name      string
		files     map[string]string
		webResult string
		wantOK    bool
	}{
		{"parts within the budget together", map[string]string{hub1: hubPart(0.5), hub2: hubPart(0.5)}, "skipped", true},
		{"parts over the budget only together", map[string]string{hub1: hubPart(0.9), hub2: hubPart(0.9)}, "skipped", false},
		{"a slow runner", map[string]string{rootRest: rootPackages, agent1: agentPart(0.25), agent2: agentPart(0.25), nonrootRest: restPart(1.4, 1.6)}, "skipped", true},
		{"a dearer package on a slow runner", map[string]string{rootRest: rootPackages, agent1: agentPart(0.25), agent2: agentPart(0.25), nonrootRest: restPart(1.4, 2.3)}, "skipped", false},
		{"a dearer package on a normal runner", map[string]string{rootRest: rootPackages, agent1: agentPart(0.25), agent2: agentPart(0.25), nonrootRest: restPart(1, 1.6)}, "skipped", false},
		{"one slow part on a slow runner's run", map[string]string{rootRest: rootPackages, agent1: agentPart(0.6), agent2: agentPart(1.8), nonrootRest: restPart(1.4, 1.4)}, "skipped", false},
		{"one slow part", map[string]string{rootRest: rootPackages, agent1: agentPart(0.3), agent2: agentPart(1.3), nonrootRest: restPart(0.9, 0.9)}, "skipped", false},
		{"reports within the budget together", map[string]string{hub1: hubPart(0.5), "1.json": webPart(0.5), "2.json": webPart(0.5)}, "success", true},
		{"reports over the budget only together", map[string]string{hub1: hubPart(0.5), "1.json": webPart(0.9), "2.json": webPart(0.9)}, "success", false},
		{"no reports from a suite that ran", map[string]string{hub1: hubPart(0.5)}, "success", false},
		{"no rows from the tests that ran", nil, "skipped", false},
		{"no rows from the tests beside a suite's reports", map[string]string{"1.json": webPart(0.5)}, "success", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				writeTestFile(t, filepath.Join(dir, name), []byte(content), 0o644)
			}
			out, err := runTimingBudgetStep(t, dir, tc.webResult, "--strict")
			if (err == nil) != tc.wantOK {
				t.Errorf("timing budget: %v, want success = %v\n%s", err, tc.wantOK, out)
			}
		})
	}
}

// Only pull requests run the changes classifier; merge_group, push, and
// workflow_dispatch run every lane fresh, and every required aggregate rejects
// any unnamed lane skip (including timing-budget). In merge_group,
// timing-budget runs in --local mode: ratio breaches warn and pass, while
// missing or broken measurements still fail the job.
func TestMergeGroupRunsEveryLaneAndChecksTimingMeasurementsWarnOnly(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	workflow := readWorkflow(t, ".github/workflows/ci.yml")
	if got, want := workflow.Jobs["changes"].If, "github.event_name == 'pull_request'"; got != want {
		t.Errorf("changes if = %q, want %q", got, want)
	}
	if got, want := workflow.Jobs["timing-budget"].If, "${{ !cancelled() }}"; got != want {
		t.Errorf("timing-budget if = %q, want %q", got, want)
	}
	tbJob := readCacheWorkflow(t, ".github/workflows/ci.yml")["timing-budget"]
	tbIdx := slices.IndexFunc(tbJob.Steps, func(step cacheWorkflowStep) bool { return step.Env["ROWS_DIR"] != "" })
	if tbIdx < 0 {
		t.Fatal("timing-budget has no step reading ROWS_DIR")
	}
	if got, want := tbJob.Steps[tbIdx].Env["BUDGET_POLICY"], "${{ github.event_name == 'merge_group' && '--local' || '--strict' }}"; got != want {
		t.Errorf("timing-budget BUDGET_POLICY = %q, want %q", got, want)
	}

	// Verify merge_group (--local) warns on an over-budget ratio without
	// failing, while still failing when measurement rows are missing or broken.
	data, err := os.ReadFile("testing-budget.json")
	if err != nil {
		t.Fatal(err)
	}
	var budget struct {
		Packages map[string]float64
	}
	if err := json.Unmarshal(data, &budget); err != nil {
		t.Fatal(err)
	}
	hubPkg := "primeradiant.com/evener/cmd/evener-hub"
	overBudget := fmt.Sprintf("SUM\t%s\t1.0\nCPU\t%s\t%f\n", hubPkg, hubPkg, 2.0*budget.Packages[hubPkg])
	brokenMeasurement := fmt.Sprintf("SUM\t%s\t1.0\nTEST\t%s\tTestX\t0.2\n", hubPkg, hubPkg)
	for _, tc := range []struct {
		name      string
		files     map[string]string
		webResult string
		wantOK    bool
	}{
		{"over-budget ratio warns without failing in merge_group", map[string]string{"hub.tsv": overBudget}, "skipped", true},
		{"missing Go measurement fails in merge_group", nil, "skipped", false},
		{"missing web report fails in merge_group", map[string]string{"hub.tsv": overBudget}, "success", false},
		{"missing CPU row fails in merge_group", map[string]string{"hub.tsv": brokenMeasurement}, "skipped", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				writeTestFile(t, filepath.Join(dir, name), []byte(content), 0o644)
			}
			out, err := runTimingBudgetStep(t, dir, tc.webResult, "--local")
			if (err == nil) != tc.wantOK {
				t.Errorf("merge_group timing-budget: %v, want success = %v\n%s", err, tc.wantOK, out)
			}
		})
	}

	// Every required aggregate must carry if: always() so skipped changes (on
	// merge_group, push, workflow_dispatch), failed lanes, and cancellations all
	// reach REQUIRE_LANES instead of leaving the required check skipped.
	needing := map[string][]string{}
	for name, job := range workflow.Jobs {
		if len(job.Steps) == 0 || !strings.Contains(job.Steps[0].Run, "REQUIRE_LANES") {
			continue
		}
		if !strings.Contains(job.If, "always()") {
			t.Errorf("%s if = %q, want always() so skipped or failed dependencies still reach REQUIRE_LANES", name, job.If)
		}
		var needs []string
		list, _ := job.Needs.([]any)
		for _, need := range list {
			lane, _ := need.(string)
			needs = append(needs, lane)
		}
		needing[name] = needs
	}
	if got := slices.Sorted(maps.Keys(needing)); !slices.Equal(got, []string{"fuzz", "race-modules", "race-root", "static", "tests", "web"}) {
		t.Fatalf("required aggregate checks = %v", got)
	}
	for name, needs := range needing {
		passes := func(event string, results map[string]string, skip string) bool {
			lanes := map[string]any{}
			for _, need := range needs {
				outputs := map[string]string{}
				if need == "changes" && skip != "" {
					outputs["skip"] = skip
				}
				lanes[need] = map[string]any{"result": cmp.Or(results[need], "success"), "outputs": outputs}
			}
			raw, err := json.Marshal(lanes)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-e", "-c", workflow.Jobs[name].Steps[0].Run)
			cmd.Env = append(os.Environ(), "RESULTS="+string(raw), "REQUIRE_LANES="+workflow.Env["REQUIRE_LANES"], "GITHUB_EVENT_NAME="+event)
			return cmd.Run() == nil
		}
		for _, event := range []string{"merge_group", "pull_request", "push", "workflow_dispatch"} {
			if !passes(event, map[string]string{"changes": "skipped"}, "") {
				t.Errorf("%s on %s failed when every lane succeeded", name, event)
			}
			for _, lane := range needs {
				if lane == "changes" {
					continue
				}
				if passes(event, map[string]string{"changes": "skipped", lane: "skipped"}, "") {
					t.Errorf("%s on %s passed when %s was skipped without changes naming it", name, event, lane)
				}
				if passes(event, map[string]string{"changes": "failure", lane: "skipped"}, fmt.Sprintf("[%q]", lane)) {
					t.Errorf("%s on %s passed when changes failed even though skip named %s", name, event, lane)
				}
				if passes(event, map[string]string{lane: "failure"}, "") {
					t.Errorf("%s on %s passed when %s failed", name, event, lane)
				}
				if passes(event, map[string]string{lane: "cancelled"}, "") {
					t.Errorf("%s on %s passed when %s was cancelled", name, event, lane)
				}
			}
		}
		for _, lane := range needs {
			if lane == "changes" {
				continue
			}
			if !passes("pull_request", map[string]string{lane: "skipped"}, fmt.Sprintf("[%q]", lane)) {
				t.Errorf("%s on pull_request rejected %s when named in changes.outputs.skip", name, lane)
			}
		}
	}
}

// timing-budget sees only what the measuring lanes hand it, so every cell that
// measures must upload its rows under the name the check downloads, and fail
// when a green run left none.
func TestEveryMeasuringLaneHandsItsRowsToTheTimingBudget(t *testing.T) {
	jobs := readCacheWorkflow(t, ".github/workflows/ci.yml")
	pattern := ""
	for _, step := range jobs["timing-budget"].Steps {
		if strings.HasPrefix(step.Uses, "actions/download-artifact@") {
			pattern = step.With["pattern"]
		}
	}
	uploaded := map[string]string{}
	for job, measured := range map[string]string{"web-unit": "EVENER_WEB_VITEST_JSON", "tests-parts": "EVENER_GATE_TIMING_TSV"} {
		for _, cell := range matrixCells(jobs[job]) {
			if cell["part"] == "checks" {
				continue // runs no vitest suite
			}
			file := ""
			for _, step := range jobs[job].Steps {
				if value := step.Env[measured]; value != "" {
					file = expandMatrix(value, cell)
				}
			}
			found := false
			for _, step := range jobs[job].Steps {
				if !strings.HasPrefix(step.Uses, "actions/upload-artifact@") || expandMatrix(step.With["path"], cell) != file || !stepRunsInCell(step, cell) {
					continue
				}
				found = true
				name := expandMatrix(step.With["name"], cell)
				if matched, err := filepath.Match(pattern, name); err != nil || !matched {
					t.Errorf("%s %v uploads its rows as %q, which the download pattern %q misses", job, cell, name, pattern)
				}
				if !strings.Contains(step.With["if-no-files-found"], "error") {
					t.Errorf("%s %v lets a green run leave no rows", job, cell)
				}
				// The download merges every artifact into one directory.
				if other := uploaded[filepath.Base(file)]; other != "" {
					t.Errorf("%s and %s both leave rows named %s", other, name, filepath.Base(file))
				}
				uploaded[filepath.Base(file)] = name
			}
			if !found {
				t.Errorf("%s %v uploads no rows from %q", job, cell, file)
			}
		}
	}
}

// The comment on a dropped pull request names the lanes that failed. The jobs
// merge-group-report needs fail with them and only restate them.
func TestMergeGroupReportNamesLanesNotTheirAggregates(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skipf("jq not installed: %v", err)
	}
	data, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Needs any                 `yaml:"needs"`
			Steps []cacheWorkflowStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	report := workflow.Jobs["merge-group-report"]
	program := regexp.MustCompile(`(?s)/jobs\?per_page=100" \\\s*--jq '([^']*)'`).FindStringSubmatch(report.Steps[0].Run)
	aggregates, _ := report.Needs.([]any)
	if program == nil || len(aggregates) == 0 {
		t.Fatal("merge-group-report needs no job, or lists no failed jobs")
	}
	type step struct {
		Name       string `json:"name"`
		Conclusion string `json:"conclusion"`
	}
	type job struct {
		step
		Steps []step `json:"steps"`
	}
	failed := func(name string) job {
		return job{step{name, "failure"}, []step{{"run", "failure"}}}
	}
	jobs := []job{failed("fuzz / agent"), failed("lint-repository")}
	for _, name := range aggregates {
		jobs = append(jobs, failed(fmt.Sprint(name)))
	}
	listing, err := json.Marshal(map[string]any{"jobs": jobs})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("jq", "-c", program[1])
	cmd.Stdin = strings.NewReader(string(listing))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("listing the failed lanes: %v\n%s", err, out)
	}
	var named []string
	if err := json.Unmarshal(out, &named); err != nil {
		t.Fatalf("the failed lanes: %v\n%s", err, out)
	}
	if len(named) != 2 || !strings.HasPrefix(named[0], "fuzz / agent") || !strings.HasPrefix(named[1], "lint-repository") {
		t.Errorf("reported %q, want the two failed lanes and none of the jobs that restate them", named)
	}
}
