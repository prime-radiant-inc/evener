package gate

import "slices"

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
)

func inModule(moduleDir string) func(string, string) bool {
	return func(_, m string) bool { return m == moduleDir }
}

func outsideModules(moduleDirs ...string) func(string, string) bool {
	return func(_, m string) bool { return !slices.Contains(moduleDirs, m) }
}

func isPackage(only string) func(string, string) bool {
	return func(dir, _ string) bool { return dir == only }
}

// catalog lists the gate's lanes in ci.yml's job order, with what each
// one runs. web-unit runs the frontend gate through the dev binary, and
// web-browser runs the Playwright E2E smoke suite against the built evener,
// which serves the hub, and evener-dev web-e2e-server; static-build's make
// build compiles the frontend into the hub. The matrix
// lanes mirror make test's TEST_SCOPE and make test-race's RACE_SCOPE and
// RACE_ROOT_PART, and race-module-shards splits the agent module across two
// cells by RACE_AGENT_PART. make fuzz replays the seed corpus in every module.
var catalog = []lane{
	{job: "web-unit", typeScript: true, builds: []string{devBinaryPackage}},
	{job: "web-browser", typeScript: true, builds: []string{runtimeBinaryPackage, devBinaryPackage}},
	{job: "native", typeScript: true},
	{job: "api-package", typeScript: true},
	{job: "static-build", typeScript: true, goSource: true},
	{job: "lint-golangci", goSource: true},
	{job: "lint-tagged", goSource: true},
	{job: "lint-repository", wholeTree: true},
	{job: "fuzz-checks", goSource: true},
	{job: "go-dependency-review", wholeTree: true},
	{job: "race-root-parts", cell: "hub", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "rest", runsPackage: func(dir, m string) bool { return m == "." && dir != hubPackage }},
	{job: "race-module-shards", cell: "agent-1", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-2", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "nonagent", runsPackage: outsideModules(".", "agent")},
	{job: "tests-parts", cell: "root", runsPackage: inModule(".")},
	{job: "tests-parts", cell: "nonroot", runsPackage: outsideModules(".")},
	{job: "hub-integration", runsPackage: isPackage(hubPackage)},
	{job: "fuzz", runsPackage: func(string, string) bool { return true }},
}

// typeScriptTrees are the directories the TypeScript lanes build and test.
// They share sources (the native app bundles frontend modules, and every
// tree imports the AppWire package), so a change in one runs them all.
var typeScriptTrees = []string{
	"cmd/evener-hub/frontend",
	"appwire-client/typescript",
	"mobile-native",
}

// readTrees are directories no lane compiles or runs: documents, scenario
// cards, and the Swift apps, whose own workflow builds them. A lane depends on
// one of their files only where its source names it, as it does on a document
// at the repository root.
var readTrees = []string{"docs", "docs-site", "ios", "specs", "test/scenarios"}

// everyLanePaths are files and directories that steer every lane: the Go
// toolchain and module graph, the make targets the lanes run, the workflow
// and its actions, the scripts the make targets call, the package that plans
// what a pull request runs, and this one.
var everyLanePaths = []string{
	".tool-versions",
	"Makefile",
	"make",
	".github",
	"scripts",
	"cmd/evener-cilanes",
	"cmd/evener-gate",
}

// everyLaneBaseNames are file names that steer every lane wherever they sit.
var everyLaneBaseNames = []string{"go.mod", "go.sum", "go.work", "go.work.sum"}
