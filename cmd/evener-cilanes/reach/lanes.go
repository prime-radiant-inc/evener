// Package reach says which CI lanes a file reaches: what each lane of
// .github/workflows/ci.yml builds, tests and reads, by the go.work modules'
// import graph and the paths source names. The pull request plan
// (cmd/evener-cilanes) skips the lanes a change does not reach, and the shadow
// gate (cmd/evener-gate) looks for results of other runs that a change left
// standing.
//
// docs/developing-evener/testing.md ("Pull Requests Skip Lanes a Change
// Cannot Reach") describes the rules.
package reach

import (
	"slices"
	"strings"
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
	repoPackage      = "."
	indexPackage     = "internal/transcriptindex"
	hubPackage       = "cmd/evener-hub"
	cliPackage       = "cmd/evener"
	devBinaryPackage = "cmd/evener-dev/bin"
	gateBinary       = "cmd/evener-dev/gatebin"
	sandboxPackage   = "agent/sandbox"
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

// Catalog lists the lanes in ci.yml's job order, with what each one runs.
// web-unit runs the frontend gate through the gate binary, and web-browser runs
// the Playwright E2E smoke suite against the built evener, which serves the
// hub, and evener-dev web-e2e-server; static-build's make build compiles the
// frontend into the hub. The per-cell lanes mirror make test's TEST_SCOPE and
// TEST_ROOT_PART and make test-race's RACE_SCOPE, RACE_ROOT_PART and
// RACE_AGENT_PART, and tests-parts/root-repo also runs agent/sandbox's tests
// that need a real bwrap. web-unit and native are matrix jobs whose cells split
// one suite, so each runs or skips whole. make fuzz replays the seed corpus in
// every module.
//
// The gate binary runs the tests of the race-root-parts, race-module-shards and
// tests-parts lanes too, and no lane of those says so. The pull request plan may
// leave that out, because merge groups run every lane: one that a change to the
// binary skips wrongly still runs before the change merges. The shadow gate
// adds it.
var Catalog = []Lane{
	{Job: "web-unit", TypeScript: true, Builds: []string{gateBinary}},
	{Job: "web-browser", TypeScript: true, Builds: []string{cliPackage, devBinaryPackage}},
	{Job: "native", TypeScript: true},
	{Job: "api-package", TypeScript: true},
	{Job: "static-build", TypeScript: true, GoSource: true},
	{Job: "lint-golangci", GoSource: true},
	{Job: "lint-tagged", GoSource: true},
	{Job: "lint-repository", WholeTree: true},
	{Job: "fuzz-checks", GoSource: true},
	{Job: "go-dependency-review", WholeTree: true},
	{Job: "race-root-parts", Cell: "hub-1", RunsPackage: isPackage(hubPackage)},
	{Job: "race-root-parts", Cell: "hub-2", RunsPackage: isPackage(hubPackage)},
	{Job: "race-root-parts", Cell: "hub-3", RunsPackage: isPackage(hubPackage)},
	{Job: "race-root-parts", Cell: "hub-4", RunsPackage: isPackage(hubPackage)},
	{Job: "race-root-parts", Cell: "cli", RunsPackage: isPackage(cliPackage)},
	{Job: "race-root-parts", Cell: "repo", RunsPackage: isPackage(repoPackage)},
	{Job: "race-root-parts", Cell: "index", RunsPackage: isPackage(indexPackage)},
	{Job: "race-root-parts", Cell: "internal", RunsPackage: internalRootPackage},
	{Job: "race-root-parts", Cell: "rest", RunsPackage: otherRootPackage},
	{Job: "race-module-shards", Cell: "agent-1", RunsPackage: inModule("agent")},
	{Job: "race-module-shards", Cell: "agent-2", RunsPackage: inModule("agent")},
	{Job: "race-module-shards", Cell: "agent-3", RunsPackage: inModule("agent")},
	{Job: "race-module-shards", Cell: "agent-subpackages", RunsPackage: inModule("agent")},
	{Job: "race-module-shards", Cell: "nonagent", RunsPackage: outsideModules(".", "agent")},
	{Job: "tests-parts", Cell: "root-hub-1", RunsPackage: isPackage(hubPackage)},
	{Job: "tests-parts", Cell: "root-hub-2", RunsPackage: isPackage(hubPackage)},
	{Job: "tests-parts", Cell: "root-cli", RunsPackage: isPackage(cliPackage)},
	{Job: "tests-parts", Cell: "root-repo", RunsPackage: isPackage(repoPackage, sandboxPackage)},
	{Job: "tests-parts", Cell: "root-index", RunsPackage: isPackage(indexPackage)},
	{Job: "tests-parts", Cell: "root-internal", RunsPackage: internalRootPackage},
	{Job: "tests-parts", Cell: "root-rest", RunsPackage: otherRootPackage},
	{Job: "tests-parts", Cell: "agent-1", RunsPackage: inModule("agent")},
	{Job: "tests-parts", Cell: "agent-2", RunsPackage: inModule("agent")},
	{Job: "tests-parts", Cell: "nonroot-rest", RunsPackage: outsideModules(".")},
	{Job: "hub-integration", RunsPackage: isPackage(hubPackage)},
	{Job: "timing-budget", WholeTree: true},
	{Job: "fuzz-parts", Cell: "agent", RunsPackage: anyPackage},
	{Job: "fuzz-parts", Cell: "others", RunsPackage: anyPackage},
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
// and its actions, the scripts the make targets call, and the programs that
// place the files.
var everyLanePaths = []string{
	".tool-versions",
	"Makefile",
	"make",
	".github",
	"scripts",
	"cmd/evener-cilanes",
	"cmd/evener-gate",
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

// SteersEveryLane reports whether a change to file runs every lane, whatever
// the workspace holds.
func SteersEveryLane(file string) bool {
	for name := range strings.SplitSeq(file, "/") {
		if slices.Contains(everyLaneNames, name) {
			return true
		}
	}
	return holding(everyLanePaths, file) != ""
}
