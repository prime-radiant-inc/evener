package cilanes

import (
	"slices"
	"strings"
)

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
	repoPackage      = "."
	indexPackage     = "internal/transcriptindex"
	hubPackage       = "cmd/evener-hub"
	cliPackage       = "cmd/evener"
	devBinaryPackage = "cmd/evener-dev/bin"
	gateBinary       = "cmd/evener-dev/gatebin"
)

func inModule(moduleDir string) func(string, string) bool {
	return func(_, m string) bool { return m == moduleDir }
}

func outsideModules(moduleDirs ...string) func(string, string) bool {
	return func(_, m string) bool { return !slices.Contains(moduleDirs, m) }
}

func anyPackage(string, string) bool { return true }

func isPackage(dirs ...string) func(string, string) bool {
	return func(dir, _ string) bool { return slices.Contains(dirs, dir) }
}

// internalRootPackage is the root module's internal part.
func internalRootPackage(dir, moduleDir string) bool {
	return moduleDir == "." && strings.HasPrefix(dir, "internal/") && dir != indexPackage
}

// otherRootPackage is the root module's rest part: every package no other part
// runs.
func otherRootPackage(dir, moduleDir string) bool {
	return moduleDir == "." && !internalRootPackage(dir, moduleDir) &&
		!slices.Contains([]string{repoPackage, indexPackage, hubPackage, cliPackage}, dir)
}

// catalog lists the skippable lanes in ci.yml's job order, with what each
// one runs. web-unit runs the frontend gate through the gate binary, and
// web-browser runs the Playwright E2E smoke suite against the built hub and
// evener-dev web-e2e-server; static-build's make build compiles the frontend
// into the hub. The per-cell lanes mirror make test's TEST_SCOPE and
// TEST_ROOT_PART and make test-race's RACE_SCOPE, RACE_ROOT_PART and
// RACE_AGENT_PART. web-unit and native are matrix jobs whose cells split one
// suite, so each runs or skips whole. make fuzz replays the seed corpus in
// every module.
var catalog = []lane{
	{job: "web-unit", typeScript: true, runsPackage: isPackage(gateBinary)},
	{job: "web-browser", typeScript: true, runsPackage: isPackage(hubPackage, devBinaryPackage)},
	{job: "native", typeScript: true},
	{job: "api-package", typeScript: true},
	{job: "static-build", typeScript: true, goSource: true},
	{job: "lint-golangci", goSource: true},
	{job: "lint-tagged", goSource: true},
	{job: "fuzz-checks", goSource: true},
	{job: "race-root-parts", cell: "hub-1", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-2", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-3", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-4", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "cli", runsPackage: isPackage(cliPackage)},
	{job: "race-root-parts", cell: "repo", runsPackage: isPackage(repoPackage)},
	{job: "race-root-parts", cell: "index", runsPackage: isPackage(indexPackage)},
	{job: "race-root-parts", cell: "internal", runsPackage: internalRootPackage},
	{job: "race-root-parts", cell: "rest", runsPackage: otherRootPackage},
	{job: "race-module-shards", cell: "agent-1", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-2", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-3", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-subpackages", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "nonagent", runsPackage: outsideModules(".", "agent")},
	{job: "tests-parts", cell: "root-hub-1", runsPackage: isPackage(hubPackage)},
	{job: "tests-parts", cell: "root-hub-2", runsPackage: isPackage(hubPackage)},
	{job: "tests-parts", cell: "root-cli", runsPackage: isPackage(cliPackage)},
	{job: "tests-parts", cell: "root-repo", runsPackage: isPackage(repoPackage)},
	{job: "tests-parts", cell: "root-index", runsPackage: isPackage(indexPackage)},
	{job: "tests-parts", cell: "root-internal", runsPackage: internalRootPackage},
	{job: "tests-parts", cell: "root-rest", runsPackage: otherRootPackage},
	{job: "tests-parts", cell: "agent-1", runsPackage: inModule("agent")},
	{job: "tests-parts", cell: "agent-2", runsPackage: inModule("agent")},
	{job: "tests-parts", cell: "nonroot-rest", runsPackage: outsideModules(".")},
	{job: "hub-integration", runsPackage: isPackage(hubPackage)},
	{job: "fuzz-parts", cell: "agent", runsPackage: anyPackage},
	{job: "fuzz-parts", cell: "others", runsPackage: anyPackage},
}

// A Cell is one cell of a job listed by cell, and the packages whose tests it
// runs.
type Cell struct {
	Name        string
	RunsPackage func(dir, moduleDir string) bool
}

// Cells are the catalog's cells of a job.
func Cells(job string) []Cell {
	var cells []Cell
	for _, l := range catalog {
		if l.job == job {
			cells = append(cells, Cell{l.cell, l.runsPackage})
		}
	}
	return cells
}

// matrixKeys names each matrix job's matrix variable in ci.yml.
var matrixKeys = map[string]string{
	"race-root-parts":    "part",
	"race-module-shards": "scope",
	"tests-parts":        "scope",
	"fuzz-parts":         "part",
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
