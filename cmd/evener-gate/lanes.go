package gate

import cilanes "primeradiant.com/evener/cmd/evener-cilanes"

// A lane is one CI job, or one cell of a job's matrix, whose result the gate
// needs. Jobs absent from the catalog always run.
type lane struct {
	// job is the job's id in .github/workflows/ci.yml.
	job string
	// cell is the matrix value this lane runs, or "" for a job without a
	// matrix.
	cell string
	// typeScript lanes run for any change inside a TypeScript tree.
	typeScript bool
	// goSource lanes analyze or compile every Go package, so any change to
	// a package's Go source runs them.
	goSource bool
	// wholeTree lanes read every file of the repository, so they run for
	// any change.
	wholeTree bool
	// runsPackage reports whether the lane runs the tests of the Go package
	// in dir, which belongs to the workspace module in moduleDir. A lane
	// runs when the change reaches a package it runs.
	runsPackage func(dir, moduleDir string) bool
	// builds are the commands the lane builds and uses without running
	// their tests, so a change to those tests alone does not run it.
	builds []string
	// provedBy says which runs' passes stand for this lane's.
	provedBy provers
}

// provers says whose pass of a lane is a pass for everyone. The event, the
// pull request and the base can decide a result as well as the tree, and then
// a run that was asked less proves less. The runner, the network and the clock
// can too, for every lane, and passLifetime bounds them.
type provers string

const (
	// anyRun means every run asks the lane the same.
	anyRun provers = "any run"
	// strictRuns means a merge group only warns about a time budget that the
	// lane enforces everywhere else.
	strictRuns provers = "strict runs"
	// noRun means the base, a label, a review or a dispatch input decides.
	noRun provers = "no run"
)

// provedIn reports whether a pass in a run this event started stands. A lane
// that does not say who proves it is proved by nobody.
func (l lane) provedIn(event string) bool {
	return l.provedBy == anyRun || l.provedBy == strictRuns && event != "merge_group"
}

func (l lane) id() string {
	if l.cell == "" {
		return l.job
	}
	return l.job + "/" + l.cell
}

const (
	hubPackage           = "cmd/evener-hub"
	runtimeBinaryPackage = "cmd/evener"
	devBinaryPackage     = "cmd/evener-dev/bin"
	sandboxPackage       = "agent/sandbox"
)

func isPackage(only string) func(string, string) bool {
	return func(dir, _ string) bool { return dir == only }
}

// catalog lists the gate's lanes in ci.yml's job order, with what each
// one runs. web-unit runs the frontend gate through the dev binary, and
// web-browser runs the Playwright E2E smoke suite against the built evener,
// which serves the hub, and evener-dev web-e2e-server; static-build's make
// build compiles the frontend into the hub. The matrix lanes mirror make
// test's TEST_SCOPE and make test-race's RACE_SCOPE and RACE_ROOT_PART, and
// race-module-shards splits the agent module across two cells by
// RACE_AGENT_PART; the dev binary runs the tests of them all. The root cell of
// tests-parts also runs agent/sandbox's tests that need a real bwrap. make
// fuzz replays the seed corpus in every module.
var catalog = []lane{
	{job: "web-unit", typeScript: true, builds: []string{devBinaryPackage}, provedBy: strictRuns},
	{job: "web-browser", typeScript: true, builds: []string{runtimeBinaryPackage, devBinaryPackage}, provedBy: anyRun},
	{job: "native", typeScript: true, provedBy: anyRun},
	{job: "api-package", typeScript: true, provedBy: anyRun},
	{job: "static-build", typeScript: true, goSource: true, provedBy: anyRun},
	{job: "lint-golangci", goSource: true, provedBy: anyRun},
	{job: "lint-tagged", goSource: true, provedBy: anyRun},
	{job: "lint-repository", wholeTree: true, provedBy: anyRun},
	{job: "fuzz-checks", goSource: true, provedBy: anyRun},
	{job: "go-dependency-review", wholeTree: true, provedBy: noRun},
	{job: "race-root-parts", cell: "hub", runsPackage: isPackage(hubPackage), builds: []string{devBinaryPackage}, provedBy: anyRun},
	{job: "race-root-parts", cell: "rest", runsPackage: func(dir, m string) bool { return m == "." && dir != hubPackage }, builds: []string{devBinaryPackage}, provedBy: anyRun},
	{job: "race-module-shards", cell: "agent-1", runsPackage: cilanes.InModule("agent"), builds: []string{devBinaryPackage}, provedBy: anyRun},
	{job: "race-module-shards", cell: "agent-2", runsPackage: cilanes.InModule("agent"), builds: []string{devBinaryPackage}, provedBy: anyRun},
	{job: "race-module-shards", cell: "nonagent", runsPackage: cilanes.OutsideModules(".", "agent"), builds: []string{devBinaryPackage}, provedBy: anyRun},
	{job: "tests-parts", cell: "root", runsPackage: func(dir, m string) bool { return m == "." || dir == sandboxPackage }, builds: []string{devBinaryPackage}, provedBy: strictRuns},
	{job: "tests-parts", cell: "nonroot", runsPackage: cilanes.OutsideModules("."), builds: []string{devBinaryPackage}, provedBy: strictRuns},
	{job: "hub-integration", runsPackage: isPackage(hubPackage), provedBy: anyRun},
	{job: "fuzz", runsPackage: func(string, string) bool { return true }, provedBy: anyRun},
}

// readTrees are directories no lane compiles or runs: documents, scenario
// cards, and the Swift apps, whose own workflow builds them. A lane depends on
// one of their files only where its source names it, as it does on a document
// at the repository root.
var readTrees = []string{"docs", "docs-site", "ios", "specs", "test/scenarios"}

// gatePackages place the files: this package, and the one whose rules it
// shares. They steer every lane, as the files cilanes.SteersEveryLane names do.
var gatePackages = []string{"cmd/evener-cilanes", "cmd/evener-gate"}

// machinery decides which checks run and how, and so could make any check
// pass. A tree whose machinery is not main's reuses nothing.
var machinery = append([]string{".github", "Makefile", "make", "scripts"}, gatePackages...)
