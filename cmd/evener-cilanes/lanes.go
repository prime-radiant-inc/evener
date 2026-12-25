package cilanes

import "slices"

// A lane is one CI job, or one cell of a job's matrix, that a pull request
// may skip. Jobs absent from the catalog always run.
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
	// runsPackage reports whether the lane runs the Go package in dir,
	// which belongs to the workspace module in moduleDir. A lane runs when
	// the change reaches a package it runs.
	runsPackage func(dir, moduleDir string) bool
}

func (l lane) id() string {
	if l.cell == "" {
		return l.job
	}
	return l.job + "/" + l.cell
}

const (
	hubPackage       = "cmd/evener-hub"
	devBinaryPackage = "cmd/evener-dev/bin"
)

// InModule matches the packages of one workspace module.
func InModule(moduleDir string) func(string, string) bool {
	return func(_, m string) bool { return m == moduleDir }
}

// OutsideModules matches the packages of every module but these.
func OutsideModules(moduleDirs ...string) func(string, string) bool {
	return func(_, m string) bool { return !slices.Contains(moduleDirs, m) }
}

func isPackage(dirs ...string) func(string, string) bool {
	return func(dir, _ string) bool { return slices.Contains(dirs, dir) }
}

// orDevBinary adds the dev binary to the packages a lane runs, for the lanes
// whose tests it runs.
func orDevBinary(runs func(string, string) bool) func(string, string) bool {
	return func(dir, m string) bool { return dir == devBinaryPackage || runs(dir, m) }
}

// catalog lists the skippable lanes in ci.yml's job order, with what each
// one runs. web-unit runs the frontend gate through the dev binary, and
// web-browser runs the Playwright E2E smoke suite against the built hub and
// evener-dev web-e2e-server; static-build's make build compiles the frontend
// into the hub. The matrix lanes mirror make test's TEST_SCOPE and make
// test-race's RACE_SCOPE and RACE_ROOT_PART, and race-module-shards splits the
// agent module across two cells by RACE_AGENT_PART; the dev binary runs the
// tests of them all. make fuzz replays the seed corpus in every module.
var catalog = []lane{
	{job: "web-unit", typeScript: true, runsPackage: isPackage(devBinaryPackage)},
	{job: "web-browser", typeScript: true, runsPackage: isPackage(hubPackage, devBinaryPackage)},
	{job: "native", typeScript: true},
	{job: "api-package", typeScript: true},
	{job: "static-build", typeScript: true, goSource: true},
	{job: "lint-golangci", goSource: true},
	{job: "lint-tagged", goSource: true},
	{job: "fuzz-checks", goSource: true},
	{job: "race-root-parts", cell: "hub", runsPackage: orDevBinary(isPackage(hubPackage))},
	{job: "race-root-parts", cell: "rest", runsPackage: orDevBinary(func(dir, m string) bool { return m == "." && dir != hubPackage })},
	{job: "race-module-shards", cell: "agent-1", runsPackage: orDevBinary(InModule("agent"))},
	{job: "race-module-shards", cell: "agent-2", runsPackage: orDevBinary(InModule("agent"))},
	{job: "race-module-shards", cell: "nonagent", runsPackage: orDevBinary(OutsideModules(".", "agent"))},
	{job: "tests-parts", cell: "root", runsPackage: orDevBinary(InModule("."))},
	{job: "tests-parts", cell: "nonroot", runsPackage: orDevBinary(OutsideModules("."))},
	{job: "hub-integration", runsPackage: isPackage(hubPackage)},
	{job: "fuzz", runsPackage: func(string, string) bool { return true }},
}

// matrixKeys names each matrix job's matrix variable in ci.yml.
var matrixKeys = map[string]string{
	"race-root-parts":    "part",
	"race-module-shards": "scope",
	"tests-parts":        "scope",
}

// typeScriptTrees are the directories the TypeScript lanes build and test.
// They share sources (the native app bundles frontend modules, and every
// tree imports the AppWire package), so a change in one runs them all.
var typeScriptTrees = []string{
	"cmd/evener-hub/frontend",
	"appwire-client/typescript",
	"mobile-native",
}

// everyLanePaths are files and directories that steer every lane: the Go
// toolchain and module graph, the make targets the lanes run, the workflow
// and its actions, and the scripts the make targets call.
var everyLanePaths = []string{
	".tool-versions",
	"Makefile",
	"make",
	".github",
	"scripts",
}

// everyLaneNames are the names of files and directories that steer every lane
// wherever they sit: the Go module graph; .gitattributes, by which Git changes
// what it writes of files whose blobs stay the same; and the marks of the other
// version control systems, on which the go command fails inside a Git repository.
var everyLaneNames = []string{
	"go.mod", "go.sum", "go.work", "go.work.sum",
	".gitattributes",
	".hg", ".svn", ".fslckout", "_FOSSIL_",
}
