package gate

import (
	"slices"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
)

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
	// noRun means the base, a label, a review, a dispatch input or the results
	// of the same run's other jobs decide.
	noRun provers = "no run"
)

// outsideMergeGroups is the condition of a job that merge groups skip.
const outsideMergeGroups = "${{ !cancelled() && github.event_name != 'merge_group' }}"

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
	gateBinaryPackage    = "cmd/evener-dev/gatebin"
	sandboxPackage       = "agent/sandbox"
)

func isPackage(only string) func(string, string) bool {
	return func(dir, _ string) bool { return dir == only }
}

// catalog lists the gate's lanes in ci.yml's job order, with what each
// one runs. web-unit runs the frontend gate through the gate binary, and
// web-browser runs the Playwright E2E smoke suite against the built evener,
// which serves the hub, and evener-dev web-e2e-server; static-build's make
// build compiles the frontend into the hub. The pull request plan's catalog
// says which packages' tests each cell of the split jobs runs, and make fuzz
// replays the seed corpus in every module.
var catalog = slices.Concat(
	[]lane{
		{job: "web-unit", typeScript: true, builds: []string{gateBinaryPackage}, provedBy: anyRun},
		{job: "web-browser", typeScript: true, builds: []string{runtimeBinaryPackage, devBinaryPackage}, provedBy: anyRun},
		{job: "native", typeScript: true, provedBy: anyRun},
		{job: "api-package", typeScript: true, provedBy: anyRun},
		{job: "static-build", typeScript: true, goSource: true, provedBy: anyRun},
		{job: "lint-golangci", goSource: true, provedBy: anyRun},
		{job: "lint-tagged", goSource: true, provedBy: anyRun},
		{job: "lint-repository", wholeTree: true, provedBy: anyRun},
		{job: "fuzz-checks", goSource: true, provedBy: anyRun},
		{job: "go-dependency-review", wholeTree: true, provedBy: noRun},
	},
	testCells("race-root-parts"),
	testCells("race-module-shards"),
	testCells("tests-parts"),
	[]lane{
		{job: "hub-integration", runsPackage: isPackage(hubPackage), provedBy: anyRun},
		{job: "timing-budget", wholeTree: true, provedBy: noRun},
	},
	cellsOf("fuzz-parts"),
)

// cellsOf are the lanes of a job that splits the Go packages by matrix cell.
func cellsOf(job string) []lane {
	var lanes []lane
	for _, c := range cilanes.Cells(job) {
		lanes = append(lanes, lane{job: job, cell: c.Name, runsPackage: c.RunsPackage, provedBy: anyRun})
	}
	return lanes
}

// testCells are the lanes of such a job whose tests the gate binary runs. The
// pull request plan leaves that binary out, because a lane it skips wrongly
// still runs in the merge group; here nothing would run it. The root-repo cell
// also runs agent/sandbox's tests that need a real bwrap.
func testCells(job string) []lane {
	lanes := cellsOf(job)
	for i := range lanes {
		lanes[i].builds = []string{gateBinaryPackage}
		if own := lanes[i].runsPackage; lanes[i].id() == "tests-parts/root-repo" {
			lanes[i].runsPackage = func(dir, m string) bool { return dir == sandboxPackage || own(dir, m) }
		}
	}
	return lanes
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
