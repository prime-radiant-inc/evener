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
	repoPackage      = "test/repo"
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
// RACE_AGENT_PART. web-unit is a matrix job whose cells split one suite, so
// it runs or skips whole. make fuzz replays the seed corpus in
// every module.
var catalog = []lane{
	{job: "web-unit", typeScript: true, runsPackage: isPackage(gateBinary)},
	{job: "web-browser", typeScript: true, runsPackage: isPackage(hubPackage, devBinaryPackage)},
	{job: "api-package", typeScript: true},
	{job: "static-build", typeScript: true, goSource: true},
	{job: "lint-golangci", goSource: true},
	{job: "lint-tagged", goSource: true},
	{job: "fuzz-checks", goSource: true},
	{job: "race-root-parts", cell: "hub-1", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-2", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-3", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-4", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-5", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-6", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-7", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "hub-8", runsPackage: isPackage(hubPackage)},
	{job: "race-root-parts", cell: "cli", runsPackage: isPackage(cliPackage)},
	{job: "race-root-parts", cell: "repo", runsPackage: isPackage(repoPackage)},
	{job: "race-root-parts", cell: "index-1", runsPackage: isPackage(indexPackage)},
	{job: "race-root-parts", cell: "index-2", runsPackage: isPackage(indexPackage)},
	{job: "race-root-parts", cell: "internal", runsPackage: internalRootPackage},
	{job: "race-root-parts", cell: "rest", runsPackage: otherRootPackage},
	{job: "race-module-shards", cell: "agent-1", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-2", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-3", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-4", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-5", runsPackage: inModule("agent")},
	{job: "race-module-shards", cell: "agent-6", runsPackage: inModule("agent")},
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
	{job: "tests-parts", cell: "agent-3", runsPackage: inModule("agent")},
	{job: "tests-parts", cell: "nonroot-rest", runsPackage: outsideModules(".")},
	{job: "hub-integration", runsPackage: isPackage(hubPackage)},
	{job: "fuzz-parts", cell: "agent", runsPackage: anyPackage},
	{job: "fuzz-parts", cell: "others", runsPackage: anyPackage},
}

// matrixKeys names each matrix job's matrix variable in ci.yml.
var matrixKeys = map[string]string{
	"race-root-parts":    "part",
	"race-module-shards": "scope",
	"tests-parts":        "scope",
	"fuzz-parts":         "part",
}

// typeScriptTrees are the directories the TypeScript lanes build and test.
// They share sources (the frontend imports the AppWire package), so a change in one runs them all.
var typeScriptTrees = []string{
	"cmd/evener-hub/frontend",
	"appwire-client/typescript",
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

// everyLaneBaseNames are file names that steer every lane wherever they sit.
var everyLaneBaseNames = []string{"go.mod", "go.sum", "go.work", "go.work.sum"}
