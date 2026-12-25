// Package reach says which CI lanes a file reaches: what each lane of
// .github/workflows/ci.yml builds, tests and reads, by the go.work modules'
// import graph and the paths source names. The pull request plan
// (cmd/evener-cilanes) skips the lanes a change does not reach, and the shadow
// gate (cmd/evener-gate) looks for results of other runs that a change left
// standing.
//
// docs/developing-evener/testing.md ("What a Change Reaches") describes the
// rules.
package reach

import (
	"slices"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
)

// A Lane is one CI job, or one cell of a job's matrix, that tests something of
// the tree.
type Lane struct {
	// Job is the job's id in .github/workflows/ci.yml.
	Job string
	// Cell is the matrix value this lane runs, or "" for a job without a
	// matrix.
	Cell string
	// TypeScript lanes run for any change inside a TypeScript tree.
	TypeScript bool
	// GoSource lanes analyze or compile every Go package, so any change to
	// a package's Go source runs them.
	GoSource bool
	// WholeTree lanes read every file of the repository, so they run for
	// any change.
	WholeTree bool
	// RunsPackage reports whether the lane runs the tests of the Go package
	// in dir, which belongs to the workspace module in moduleDir. A lane
	// runs when the change reaches a package it runs.
	RunsPackage func(dir, moduleDir string) bool
	// Builds are the commands the lane builds and uses without running
	// their tests, so a change to those tests alone does not run it.
	Builds []string
}

// ID names the lane by its job and cell.
func (l Lane) ID() string {
	if l.Cell == "" {
		return l.Job
	}
	return l.Job + "/" + l.Cell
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

// Catalog lists the lanes in ci.yml's job order, with what each one runs.
// web-unit runs the frontend gate through the gate binary, and web-browser runs
// the Playwright E2E smoke suite against the built evener, which serves the
// hub, and evener-dev web-e2e-server; static-build's make build compiles the
// frontend into the hub. The pull request plan's catalog says which packages'
// tests each cell of the split jobs runs, and make fuzz replays the seed corpus
// in every module.
var Catalog = slices.Concat(
	[]Lane{
		{Job: "web-unit", TypeScript: true, Builds: []string{gateBinaryPackage}},
		{Job: "web-browser", TypeScript: true, Builds: []string{runtimeBinaryPackage, devBinaryPackage}},
		{Job: "native", TypeScript: true},
		{Job: "api-package", TypeScript: true},
		{Job: "static-build", TypeScript: true, GoSource: true},
		{Job: "lint-golangci", GoSource: true},
		{Job: "lint-tagged", GoSource: true},
		{Job: "lint-repository", WholeTree: true},
		{Job: "fuzz-checks", GoSource: true},
		{Job: "go-dependency-review", WholeTree: true},
	},
	cellsOf("race-root-parts"),
	cellsOf("race-module-shards"),
	cellsOf("tests-parts"),
	[]Lane{
		{Job: "hub-integration", RunsPackage: isPackage(hubPackage)},
		{Job: "timing-budget", WholeTree: true},
	},
	cellsOf("fuzz-parts"),
)

// cellsOf are the lanes of a job that splits the Go packages by matrix cell.
// The root-repo cell also runs agent/sandbox's tests that need a real bwrap.
func cellsOf(job string) []Lane {
	var lanes []Lane
	for _, c := range cilanes.Cells(job) {
		l := Lane{Job: job, Cell: c.Name, RunsPackage: c.RunsPackage}
		if l.ID() == "tests-parts/root-repo" {
			l.RunsPackage = func(dir, m string) bool { return dir == sandboxPackage || c.RunsPackage(dir, m) }
		}
		lanes = append(lanes, l)
	}
	return lanes
}

// readTrees are directories no lane compiles or runs: documents, scenario
// cards, and the Swift apps, whose own workflow builds them. A lane depends on
// one of their files only where its source names it, as it does on a document
// at the repository root.
var readTrees = []string{"docs", "docs-site", "ios", "specs", "test/scenarios"}

// gatePackages place the files: this package and those that use it. They steer
// every lane, as the files cilanes.SteersEveryLane names do.
var gatePackages = []string{"cmd/evener-cilanes", "cmd/evener-gate"}
