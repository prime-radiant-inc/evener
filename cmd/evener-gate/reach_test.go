package gate

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fixtureFiles is a small workspace shaped like the real one: a root module
// holding the hub, the dev binary and the evener command, a separate agent
// module, a llm module that nothing in the root module imports, and the
// TypeScript trees beside them.
func fixtureFiles() map[string]string {
	return map[string]string{
		"go.work": "go 1.27.0\n\nuse (\n\t.\n\t./agent\n\t./llm\n)\n",
		"go.mod":  "module fixture.test/repo\n\ngo 1.27.0\n",
		"evener_test.go": `package repo_test

import "os"

var _, _ = os.ReadFile("README.md")
`,
		"cmd/evener-hub/hub.go": `package hub

import "fixture.test/repo/agent/session"

var _ = session.Name
`,
		"cmd/evener-hub/webnext.go": `package hub

import "embed"

//go:embed frontend/dist
var dist embed.FS
`,
		"cmd/evener-hub/hub_test.go": `package hub

import (
	"os"
	"os/exec"
	"path/filepath"
)

var _ = exec.Command("go", "build", "-o", "bin", "./cmd/evener/")
var _, _ = os.ReadFile(filepath.Join("frontend", "src", "turn.ts"))
`,
		"cmd/evener/main.go": `package main

import (
	_ "fixture.test/repo/cmd/evener-hub"
	"fixture.test/repo/cmd/evener/internal/cli"
)

func main() { cli.Run() }
`,
		// Like internal/devtool/shardrun: production code naming the
		// command it builds, which agent tests import.
		"internal/prebuilt/prebuilt.go": "package prebuilt\n\nconst Target = \"./cmd/evener\"\n",
		"agent/leaf/leaf_test.go": `package leaf

import "fixture.test/repo/internal/prebuilt"

var _ = prebuilt.Target
`,
		"agent/session/session_test.go":  "package session\n",
		"cmd/evener/internal/cli/cli.go": "package cli\n\nfunc Run() {}\n",
		"cmd/evener-dev/bin/main.go": `package main

import "fixture.test/repo/agent/tool"

func main() { tool.Use() }
`,
		"cmd/evener-dev/gatebin/main.go": `package main

import "fixture.test/repo/internal/gatekit"

func main() { gatekit.Run() }
`,
		"internal/gatekit/gatekit.go":         "package gatekit\n\nfunc Run() {}\n",
		"cmd/evener-doctor/doctor.go":         "package doctor\n",
		"cmd/evener-hub/testdata/fixture.go":  "package fixture\n",
		"cmd/evener-hub/testdata/fixture.txt": "data\n",
		"agent/go.mod":                        "module fixture.test/repo/agent\n\ngo 1.27.0\n",
		"agent/session/session.go":            "package session\n\nconst Name = \"s\"\n",
		"agent/tool/tool.go":                  "package tool\n\nfunc Use() {}\n",
		"agent/leaf/leaf.go":                  "package leaf\n\nimport \"strings\"\n\nvar _ = strings.Split(\"a.b\", \".\")\nvar _ = \"..\"\nvar _ = \"main.go\"\n",
		"agent/testdata/task/go.mod":          "module task\n",
		"agent/testdata/task/task.go":         "package task\n",
		"llm/go.mod":                          "module fixture.test/repo/llm\n\ngo 1.27.0\n",
		"llm/llm.go":                          "package llm\n",
		"llm/llm_test.go": `package llm

import (
	"os"
	"path/filepath"
)

var _, _ = os.ReadFile(filepath.Join("..", "mobile-native", "app.json"))
`,
		"tools/standalone/go.mod":                         "module standalone\n",
		"tools/standalone/main.go":                        "package main\n",
		"cmd/evener-hub/frontend/src/turn.ts":             "export {};\n",
		"cmd/evener-hub/frontend/src/other.ts":            "export {};\n",
		"cmd/evener-hub/frontend/dist/PLACEHOLDER":        "\n",
		"appwire-client/typescript/src/index.ts":          "export {};\n",
		"mobile-native/app.json":                          "{}\n",
		"mobile-native/src/app.tsx":                       "export {};\n",
		"docs/developing-evener/testing.md":               "# Testing\n",
		"scripts/gate/run.go":                             "package main\n",
		"scripts/gate/run.sh":                             "#!/bin/sh\n",
		"make/testing.mk":                                 "test:\n",
		"Makefile":                                        "include make/*.mk\n",
		".github/workflows/ci.yml":                        fixtureWorkflow(),
		".tool-versions":                                  "golang 1.27.0\n",
		"go.sum":                                          "",
		"cmd/evener-hub/frontend/scripts/guard/run.mjs":   "export {};\n",
		"cmd/evener-hub/frontend/src/dev/fixtures/tsv.go": "package fixtures\n",
	}
}

// fixtureWorkflow is a ci.yml with every job and matrix cell of the catalog,
// each matrix job naming its cells the way ci.yml does. Its jobs may take 30
// minutes.
func fixtureWorkflow() string {
	cells := map[string][]string{}
	for _, l := range catalog {
		cells[l.job] = append(cells[l.job], l.cell)
	}
	var out strings.Builder
	out.WriteString("name: CI\njobs:\n")
	for _, job := range slices.Sorted(maps.Keys(cells)) {
		out.WriteString("  " + job + ":\n    runs-on: ubuntu-24.04\n    timeout-minutes: 30\n")
		if key, ok := matrixKeys[job]; ok {
			out.WriteString("    name: " + job + " / ${{ matrix." + key + " }}\n")
			out.WriteString("    strategy:\n      matrix:\n        " + key + ": [" + strings.Join(cells[job], ", ") + "]\n")
		}
	}
	return out.String()
}

// memoryTree is a tree of the files, with their contents' digests for blob
// ids.
func memoryTree(files map[string]string) *tree {
	entries, contents := map[string]treeFile{}, map[string][]byte{}
	for name, content := range files {
		blob := digest([]byte(content))
		entries[name] = treeFile{mode: "100644", blob: blob}
		contents[blob] = []byte(content)
	}
	return newTree("memory", entries, func(ids []string, each func(string, []byte) error) error {
		for _, id := range ids {
			if err := each(id, contents[id]); err != nil {
				return err
			}
		}
		return nil
	})
}

// writeFixture writes the files under a temporary root and returns the root.
func writeFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// reached are the lanes that read one of the changed files, by id.
type reached map[string]bool

func (r reached) runs(id string) bool { return r[id] }

func reachedBy(ws *workspace, changed []string) reached {
	r := reached{}
	for _, file := range changed {
		for i, reads := range ws.lanesReading(file) {
			if reads {
				r[catalog[i].id()] = true
			}
		}
	}
	return r
}

// reach is what a change to the fixture reaches.
func reach(t *testing.T, changed ...string) reached {
	t.Helper()
	return reachWith(t, nil, changed...)
}

// reachWith is what a change reaches in the fixture plus extra files.
func reachWith(t *testing.T, extra map[string]string, changed ...string) reached {
	t.Helper()
	files := fixtureFiles()
	maps.Copy(files, extra)
	ws, err := loadWorkspace(memoryTree(files))
	if err != nil {
		t.Fatal(err)
	}
	return reachedBy(ws, changed)
}

func allLaneIDs() []string {
	var ids []string
	for _, l := range catalog {
		ids = append(ids, l.id())
	}
	return ids
}

// requireRuns checks the change reaches exactly the lanes named and those that
// read the whole repository.
func requireRuns(t *testing.T, p reached, want ...string) {
	t.Helper()
	var got []string
	for _, id := range allLaneIDs() {
		if p.runs(id) {
			got = append(got, id)
		}
	}
	for _, l := range catalog {
		if l.wholeTree {
			want = append(want, l.id())
		}
	}
	slices.Sort(got)
	want = slices.Compact(slices.Sorted(slices.Values(want)))
	if !slices.Equal(got, want) {
		t.Fatalf("lanes run = %q\nwant %q", got, want)
	}
}

func TestUnknownPathRunsEveryLane(t *testing.T) {
	for _, changed := range []string{
		"install.sh",
		"cmd/evener-hub/testdata/fixture.txt",
		"testing-budget.json",
	} {
		t.Run(changed, func(t *testing.T) {
			requireRuns(t, reach(t, changed), allLaneIDs()...)
		})
	}
}

func TestToolchainAndBuildFilesRunEveryLane(t *testing.T) {
	for _, changed := range []string{
		"go.mod",
		"go.sum",
		"go.work",
		"go.work.sum",
		"agent/go.mod",
		"agent/go.sum",
		".tool-versions",
		"Makefile",
		"make/testing.mk",
		".github/workflows/ci.yml",
		".github/actions/setup-toolchain/action.yml",
		"scripts/gate/run.sh",
		"scripts/gate/run.go",
	} {
		t.Run(changed, func(t *testing.T) {
			requireRuns(t, reach(t, changed), allLaneIDs()...)
		})
	}
}

// Git writes a checkout as .gitattributes says, so one changes what lanes see
// in files whose blobs stay the same. The go command looks for the marks of
// other version control systems above each command it builds, and fails on one
// inside a Git repository.
func TestFilesThatSteerGitOrTheGoCommandRunEveryLaneFromAnyDirectory(t *testing.T) {
	for _, dir := range []string{"docs", "cmd/evener-hub/frontend/src", "agent/leaf"} {
		for _, name := range []string{".gitattributes", ".hg/store", ".svn/entries", ".fslckout", "_FOSSIL_"} {
			changed := dir + "/" + name
			t.Run(changed, func(t *testing.T) {
				requireRuns(t, reach(t, changed), allLaneIDs()...)
			})
		}
	}
}

// Go source that is not a workspace package's own source is read as data or
// built as a fixture, so nothing proves which lane it reaches.
func TestGoSourceOutsideWorkspacePackagesRunsEveryLane(t *testing.T) {
	for _, changed := range []string{
		"cmd/evener-hub/testdata/fixture.go",
		"agent/testdata/task/task.go",
		"tools/standalone/main.go",
		"cmd/evener-hub/_scratch/x.go",
		"cmd/evener-hub/.hidden/x.go",
	} {
		t.Run(changed, func(t *testing.T) {
			requireRuns(t, reach(t, changed), allLaneIDs()...)
		})
	}
}

// The go command compiles C, assembly and the like beside a package's Go
// source, and a package it cannot compile them for does not load. Away from Go
// source they are files like any other.
func TestSourceInOtherLanguagesRunsEveryLaneOnlyBesideGoSource(t *testing.T) {
	example := map[string]string{"docs/examples/server/main.go": "package main\n\nfunc main() {}\n"}
	for _, changed := range []string{
		"docs/examples/server/add.c",
		"docs/examples/server/add_amd64.s",
		"docs/examples/server/add.syso",
		"cmd/evener-hub/frontend/src/dev/fixtures/add.cpp",
	} {
		t.Run(changed, func(t *testing.T) {
			requireRuns(t, reachWith(t, example, changed), allLaneIDs()...)
		})
	}
	requireRuns(t, reachWith(t, example, "docs/examples/add.c"))
	requireRuns(t, reachWith(t, example, "docs/examples/server/README.md"))
}

// The Go source lanes analyze or compile every package, so any Go change
// runs them.
var goSourceLanes = []string{"static-build", "lint-golangci", "lint-tagged", "fuzz-checks"}

// The lanes that split one package set, or one module, across runners.
var (
	fuzzLanes      = []string{"fuzz-parts/agent", "fuzz-parts/others"}
	agentTestLanes = []string{"tests-parts/agent-1", "tests-parts/agent-2", "tests-parts/nonroot-rest"}
	agentRaceLanes = []string{
		"race-module-shards/agent-1", "race-module-shards/agent-2", "race-module-shards/agent-3",
		"race-module-shards/agent-subpackages",
	}
	nonagentLanes = []string{"tests-parts/nonroot-rest", "race-module-shards/nonagent"}
	hubPartLanes  = []string{
		"tests-parts/root-hub-1", "tests-parts/root-hub-2",
		"race-root-parts/hub-1", "race-root-parts/hub-2", "race-root-parts/hub-3", "race-root-parts/hub-4",
	}
	cliPartLanes      = []string{"tests-parts/root-cli", "race-root-parts/cli"}
	repoPartLanes     = []string{"tests-parts/root-repo", "race-root-parts/repo"}
	internalPartLanes = []string{"tests-parts/root-internal", "race-root-parts/internal"}
	restPartLanes     = []string{"tests-parts/root-rest", "race-root-parts/rest"}
)

func TestLeafAgentPackageRunsOnlyTheAgentModuleLanes(t *testing.T) {
	requireRuns(t, reach(t, "agent/leaf/leaf.go"), slices.Concat(fuzzLanes, agentTestLanes, agentRaceLanes, goSourceLanes)...)
}

// The root lane runs agent/sandbox's tests of a real sandbox beside its own
// module's.
func TestTheSandboxPackageRunsTheRootTestLane(t *testing.T) {
	for _, changed := range []string{"agent/sandbox/sandbox.go", "agent/sandbox/sandbox_test.go"} {
		if !reachWith(t, map[string]string{"agent/sandbox/sandbox.go": "package sandbox\n"}, changed).runs("tests-parts/root-repo") {
			t.Errorf("%s does not run it", changed)
		}
	}
}

// The hub imports agent/session and cmd/evener imports the hub, so a change
// there reaches every lane that runs either, through the import graph; and
// agent/leaf's tests build cmd/evener through internal/prebuilt.
func TestImportedAgentPackageRunsTheLanesOfItsImporters(t *testing.T) {
	requireRuns(t, reach(t, "agent/session/session.go"), slices.Concat([]string{
		"hub-integration",
		"web-browser",
	}, fuzzLanes, agentTestLanes, agentRaceLanes, hubPartLanes, cliPartLanes, internalPartLanes, goSourceLanes)...)
}

// A package's tests are not part of what its importers build, so a change
// to them runs only the lanes that run the package itself.
func TestTestOnlyChangeRunsOnlyItsOwnPackagesLanes(t *testing.T) {
	requireRuns(t, reach(t, "agent/session/session_test.go"), slices.Concat(fuzzLanes, agentTestLanes, agentRaceLanes, goSourceLanes)...)
}

// The browser gate starts its server from the dev binary, so the packages that
// binary imports reach web-browser. The other lanes run on the gate binary.
func TestDevBinaryDependencyRunsWebBrowser(t *testing.T) {
	requireRuns(t, reach(t, "agent/tool/tool.go"), slices.Concat([]string{
		"web-browser",
	}, fuzzLanes, agentTestLanes, agentRaceLanes, restPartLanes, goSourceLanes)...)
}

// The gate binary runs the web unit checks, and the tests of every lane that
// splits them, whichever package those are of.
func TestGateBinaryDependencyRunsTheLanesItRuns(t *testing.T) {
	split := slices.DeleteFunc(allLaneIDs(), func(id string) bool {
		return !strings.HasPrefix(id, "race-") && !strings.HasPrefix(id, "tests-parts/")
	})
	requireRuns(t, reach(t, "internal/gatekit/gatekit.go"), slices.Concat([]string{
		"web-unit",
	}, fuzzLanes, split, goSourceLanes)...)
}

// The hub's tests build ./cmd/evener, and agent/leaf's tests import
// internal/prebuilt, which names it; so a package the command imports
// reaches both packages' lanes although neither imports it.
func TestPackageBuiltByATestRunsThatTestsLanes(t *testing.T) {
	requireRuns(t, reach(t, "cmd/evener/internal/cli/cli.go"), slices.Concat([]string{
		"hub-integration",
		"web-browser",
	}, fuzzLanes, agentTestLanes, agentRaceLanes, hubPartLanes, cliPartLanes, internalPartLanes, restPartLanes, goSourceLanes)...)
}

// The web lanes build the commands they need and run none of their tests.
func TestTestOnlyChangeToABuiltCommandRunsNoWebLane(t *testing.T) {
	for _, changed := range []string{"cmd/evener/main_test.go", "cmd/evener-hub/hub_test.go", "cmd/evener-dev/bin/main_test.go"} {
		t.Run(changed, func(t *testing.T) {
			p := reach(t, changed)
			if p.runs("web-unit") || p.runs("web-browser") {
				t.Errorf("web lanes run: %v", p)
			}
		})
	}
	if p := reach(t, "cmd/evener/main.go"); !p.runs("web-browser") {
		t.Error("web-browser does not run for the command it serves the hub from")
	}
}

func TestRootModuleLeafRunsOnlyTheRootRestLanes(t *testing.T) {
	requireRuns(t, reach(t, "cmd/evener-doctor/doctor.go"), slices.Concat(fuzzLanes, restPartLanes, goSourceLanes)...)
}

// A deleted package's files no longer exist, and the change still reaches
// every lane its module's tests belong to.
func TestDeletedPackageStillRunsItsModuleLanes(t *testing.T) {
	requireRuns(t, reach(t, "cmd/evener-gone/gone.go"), slices.Concat(fuzzLanes, restPartLanes, goSourceLanes)...)
}

// The TypeScript lanes, plus the build that embeds the frontend.
var typeScriptLanes = []string{"web-unit", "web-browser", "native", "api-package", "static-build"}

// The hub's tests read frontend/src by path, so a frontend change runs the
// hub's lanes. Only its tests read it, so the hub's importers (cmd/evener,
// and through it agent/leaf's tests) stay skipped.
func TestFrontendChangeRunsTheGoPackagesThatReadIt(t *testing.T) {
	requireRuns(t, reach(t, "cmd/evener-hub/frontend/src/turn.ts"), slices.Concat([]string{
		"hub-integration",
	}, fuzzLanes, hubPartLanes, typeScriptLanes)...)
}

// The hub names frontend/src/turn.ts and the frontend/dist directory, and
// nothing else in the frontend: a sibling source reaches no Go lane.
func TestFrontendFileNoGoPackageNamesRunsOnlyTheTypeScriptLanes(t *testing.T) {
	for _, changed := range []string{
		"cmd/evener-hub/frontend/src/other.ts",
		"cmd/evener-hub/frontend/scripts/guard/run.mjs",
		"appwire-client/typescript/src/index.ts",
		"mobile-native/src/app.tsx",
	} {
		t.Run(changed, func(t *testing.T) {
			requireRuns(t, reach(t, changed), typeScriptLanes...)
		})
	}
}

// //go:embed names a path the package compiles in, so what embeds it is
// changed for every importer too: cmd/evener, and agent/leaf's tests. A
// package whose pattern matches nothing does not even load, so the lanes that
// load every package read the file as well.
func TestEmbeddedFileRunsTheEmbeddingPackagesLanes(t *testing.T) {
	requireRuns(t, reach(t, "cmd/evener-hub/frontend/dist/PLACEHOLDER"), slices.Concat([]string{
		"lint-golangci", "lint-tagged", "fuzz-checks",
		"hub-integration",
	}, fuzzLanes, agentTestLanes, agentRaceLanes, hubPartLanes, cliPartLanes, internalPartLanes, typeScriptLanes)...)
}

// An embedded directory takes in its Go files too, tests and all: they are a
// package of their own that nothing imports, and part of the build of the
// package that embeds them. A pattern that does not match them does not.
func TestEmbeddedGoSourceRunsTheEmbeddingPackagesLanes(t *testing.T) {
	bundle := map[string]string{
		"internal/bundled/bundled.go":               "package bundled\n\nimport \"embed\"\n\n//go:embed agents/*.md all:skills \"all:more skills\" `raw ones`\nvar Files embed.FS\n",
		"internal/bundled/agents/helper/run.go":     "package helper\n",
		"internal/bundled/skills/jobs/poll.go":      "package main\n",
		"internal/bundled/skills/jobs/poll_test.go": "package main\n",
		"internal/bundled/more skills/jobs/poll.go": "package main\n",
		"internal/bundled/raw ones/poll.go":         "package main\n",
		"agent/tool/tool.go":                        "package tool\n\nimport _ \"fixture.test/repo/internal/bundled\"\n\nfunc Use() {}\n",
	}
	embedder := reachWith(t, bundle, "internal/bundled/bundled.go")
	if !embedder.runs("race-module-shards/agent-1") || !embedder.runs("web-browser") {
		t.Fatalf("the embedding package reaches %v", embedder)
	}
	for _, file := range []string{
		"internal/bundled/skills/jobs/poll.go", "internal/bundled/skills/jobs/poll_test.go",
		"internal/bundled/more skills/jobs/poll.go", "internal/bundled/raw ones/poll.go",
	} {
		if got := reachWith(t, bundle, file); !maps.Equal(got, embedder) {
			t.Errorf("%s reaches %v, and the package that embeds it %v", file, got, embedder)
		}
	}
	if got := reachWith(t, bundle, "internal/bundled/agents/helper/run.go"); got.runs("race-module-shards/agent-1") {
		t.Errorf("a Go file no pattern matches reaches %v", got)
	}
}

// llm's test reads ../mobile-native/app.json, resolved from its own directory.
func TestPackageRelativeReadRunsTheReadersLanes(t *testing.T) {
	requireRuns(t, reach(t, "mobile-native/app.json"), slices.Concat(fuzzLanes, nonagentLanes, typeScriptLanes)...)
}

// Go source inside a TypeScript tree is both: a root module package's source
// and a change to the tree.
func TestGoSourceInsideATypeScriptTreeIsAPackageAndATreeChange(t *testing.T) {
	requireRuns(t, reach(t, "cmd/evener-hub/frontend/src/dev/fixtures/tsv.go"), slices.Concat(fuzzLanes, restPartLanes, goSourceLanes, typeScriptLanes)...)
}

// "." and ".." are everywhere in Go source (string splits, relative walks
// from a package directory) and name no package: the root package's own
// change reaches only the root module.
func TestRootPackageChangeRunsOnlyTheRootModuleLanes(t *testing.T) {
	requireRuns(t, reach(t, "evener_test.go"), slices.Concat(fuzzLanes, repoPartLanes, goSourceLanes)...)
}

// A test that walks or lists the repository from its root reads every file,
// and no name says which, so every change reaches it: agent/leaf's change
// and a frontend source alike run the llm module's lanes. A file that names
// the root and walks any directory counts, since the rule does not follow
// where a walk starts.
func TestTestWalkingTheWholeRepositoryIsReachedByEveryChange(t *testing.T) {
	for name, audit := range map[string]string{
		"walks from a climb to the root": `package audit

import (
	"io/fs"
	"path/filepath"
)

var _ = filepath.WalkDir(filepath.Join("..", ".."), func(string, fs.DirEntry, error) error { return nil })
`,
		"walks the root through fs": `package audit

import (
	"io/fs"
	"os"
)

var _ = fs.WalkDir(os.DirFS("../.."), ".", nil)
`,
		"lists tracked files from a climb to the root": `package audit

import "os/exec"

var list = exec.Command("git", "-C", "../..", "ls-files", "-z")
`,
		"walks the root after a benchmark": `package audit

import (
	"io/fs"
	"os"
	"testing"
)

func BenchmarkNothing(b *testing.B) {}

func TestWalk(t *testing.T) {
	_ = fs.WalkDir(os.DirFS("../.."), ".", nil)
}
`,
		"names the root and walks another directory": `package audit

import (
	"io/fs"
	"path/filepath"
)

var root = filepath.Join("..", "..")
var _ = filepath.WalkDir("/tmp/state", func(string, fs.DirEntry, error) error { return nil })
`,
		"lists tracked files from git's top level": `package audit

import "os/exec"

var top = exec.Command("git", "rev-parse", "--show-toplevel")
var list = exec.Command("git", "ls-files", "-z")
`,
	} {
		t.Run(name, func(t *testing.T) {
			extra := map[string]string{"llm/audit/audit_test.go": audit}
			requireRuns(t, reachWith(t, extra, "agent/leaf/leaf.go"), slices.Concat([]string{
				"race-module-shards/nonagent",
			}, fuzzLanes, agentTestLanes, agentRaceLanes, goSourceLanes)...)
			requireRuns(t, reachWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), slices.Concat(fuzzLanes, nonagentLanes, typeScriptLanes)...)
		})
	}
}

// A root package test runs at the repository root, so listing files there
// lists the whole repository with no climb to name it.
func TestRootPackageTestListingFilesIsReachedByEveryChange(t *testing.T) {
	extra := map[string]string{"audit_test.go": `package evener_test

import "os/exec"

var list = exec.Command("git", "ls-files", "-z")
`}
	requireRuns(t, reachWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), slices.Concat(fuzzLanes, repoPartLanes, typeScriptLanes)...)
}

// A climb to the root only says where the paths a test names start: a test
// that builds or reads named paths from there depends on those paths, which
// the names already show. A walk or a listing reads the whole repository
// only when it starts at the root, so walking a temporary directory or
// listing a temporary repository, and a ".." the test hands its code as
// input, reach nothing a change here touches.
func TestTestNamingTheRootWithoutReadingItIsNotReachedByEveryChange(t *testing.T) {
	for name, test := range map[string]string{
		"climbs to the root to build from it": `package audit

import (
	"os/exec"
	"path/filepath"
)

var build = exec.Command("go", "build", "./cmd/evener")
var dir = filepath.Join("..", "..")
`,
		"lists a temporary repository": `package audit

import "os/exec"

var list = exec.Command("git", "-C", "/tmp/fixture", "ls-files", "-z")
`,
		"walks a temporary directory": `package audit

import (
	"io/fs"
	"path/filepath"
)

var _ = filepath.WalkDir("/tmp/fixture", func(string, fs.DirEntry, error) error { return nil })
`,
		"walks the repository in a benchmark, which no lane runs": `package audit

import (
	"io/fs"
	"os"
	"testing"
)

func BenchmarkWalk(b *testing.B) {
	_ = fs.WalkDir(os.DirFS("../.."), ".", nil)
}
`,
		"hands its code a climb as input": `package audit

var hostile = []string{"..", "../..", "a/b"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			extra := map[string]string{"llm/audit/audit_test.go": test}
			requireRuns(t, reachWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), typeScriptLanes...)
		})
	}
}

// Production code that lists a repository's files lists the user's
// repository, not this one, so it reads nothing of a change here.
func TestProductionListingTrackedFilesIsNotAWholeRepositoryRead(t *testing.T) {
	extra := map[string]string{"llm/worktree.go": `package llm

import "os/exec"

var list = exec.Command("git", "ls-files", "-z")
`}
	requireRuns(t, reachWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), typeScriptLanes...)
}

// TypeScript tests that pin Go constants read the Go source itself: a ?raw
// import resolved from the importing file, or a path resolved from the
// tree, where vitest runs. A change to that Go file runs the TypeScript
// lanes; Go nothing in a tree names still skips them.
func TestGoFileATypeScriptTestReadsRunsTheTypeScriptLanes(t *testing.T) {
	leafLanes := slices.Concat(fuzzLanes, agentTestLanes, agentRaceLanes, goSourceLanes)
	for name, reader := range map[string]map[string]string{
		"raw import from the file": {"appwire-client/typescript/src/leaf.test.ts": "import leafGo from \"../../../agent/leaf/leaf.go?raw\";\n"},
		"path from the tree":       {"mobile-native/src/leaf.test.ts": "const s = readFileSync(path.resolve(process.cwd(), '../agent/leaf/leaf.go'), 'utf8');\n"},
		"segments of a join":       {"mobile-native/src/leaf.test.ts": "const s = readFileSync(join(root, \"agent\", \"leaf\", \"leaf.go\"), \"utf8\");\n"},
		"end of a template":        {"mobile-native/src/leaf.test.ts": "const s = readFileSync(`${root}/leaf/leaf.go`, \"utf8\");\n"},
		"name made in a template":  {"mobile-native/src/leaf.test.ts": "const s = readFileSync(join(dir, `${name}af.go`), \"utf8\");\n"},
	} {
		t.Run(name, func(t *testing.T) {
			requireRuns(t, reachWith(t, reader, "agent/leaf/leaf.go"), append(leafLanes, typeScriptLanes...)...)
			requireRuns(t, reachWith(t, reader, "agent/leaf/leaf_test.go"), leafLanes...)
		})
	}
}

// A glob names no file, so every Go file in the directory it searches, new
// ones included, runs the TypeScript lanes.
func TestGoFileATypeScriptGlobCoversRunsTheTypeScriptLanes(t *testing.T) {
	p := reachWith(t, map[string]string{
		"appwire-client/typescript/src/leaf.test.ts": "import.meta.glob(\"../../../agent/leaf/*.go\");\n",
		"agent/leaf/new.go":                          "package leaf\n",
	}, "agent/leaf/new.go")
	for _, id := range typeScriptLanes {
		if !p.runs(id) {
			t.Errorf("%s does not run", id)
		}
	}
}

// No lane compiles a document, a scenario card or the Swift apps, so a change
// to one runs only the lanes that read every file, unless source names it. The
// fixture's root test names README.md.
func TestFileInAReadTreeRunsOnlyTheLanesThatNameIt(t *testing.T) {
	readers := slices.Concat(fuzzLanes, nonagentLanes)
	for name, tc := range map[string]struct {
		source  map[string]string
		changed string
		want    []string
	}{
		"nothing names it":                  {nil, "docs/developing-evener/testing.md", nil},
		"Swift source nothing names":        {nil, "ios/App/App.swift", nil},
		"a root test names a root document": {nil, "README.md", slices.Concat(fuzzLanes, repoPartLanes)},
		"a test names it": {
			map[string]string{"llm/docs_test.go": "package llm\n\nconst guide = \"../docs/guide.md\"\n"},
			"docs/guide.md", readers,
		},
		"a test names a directory holding it": {
			map[string]string{"llm/docs_test.go": "package llm\n\nconst dir = \"../docs/guides\"\n"},
			"docs/guides/start.md", readers,
		},
		"a test globs a directory holding it": {
			map[string]string{"llm/docs_test.go": "package llm\n\nconst pages = \"../docs/*.md\"\n"},
			"docs/guide.md", readers,
		},
		"a test climbs to the root and joins the tree's name": {
			map[string]string{"llm/docs_test.go": "package llm\n\nvar root, dir = \"..\", \"docs\"\n"},
			"docs/guide.md", readers,
		},
		"a test uses the tree's name as a word": {
			map[string]string{"llm/docs_test.go": "package llm\n\nconst label = \"docs\"\n"},
			"docs/guide.md", nil,
		},
		"TypeScript names it": {
			map[string]string{"mobile-native/src/guide.test.ts": "readFileSync(`${root}/docs/guide.md`);\n"},
			"docs/guide.md", typeScriptLanes,
		},
		"TypeScript joins the tree's name": {
			map[string]string{"mobile-native/src/guide.test.ts": "read(path.join(dirname(here), \"docs\", name));\n"},
			"docs/guide.md", typeScriptLanes,
		},
		"TypeScript that reads files breaks off at the tree": {
			map[string]string{"mobile-native/src/guide.test.ts": "import fs from \"node:fs\";\nfs.readFileSync(`../docs/${name}`);\n"},
			"docs/guide.md", typeScriptLanes,
		},
		"TypeScript that reads files makes up a name in its directory": {
			map[string]string{"mobile-native/src/guide.test.ts": "import fs from \"node:fs\";\nfs.readFileSync(`../docs/guides/on-${name}.md`);\n"},
			"docs/guides/on-start.md", typeScriptLanes,
		},
		"TypeScript globs a directory holding it": {
			map[string]string{"mobile-native/src/guide.test.ts": "import { globSync } from \"glob\";\nglobSync(\"../docs/*.md\");\n"},
			"docs/guide.md", typeScriptLanes,
		},
		"TypeScript shows a pattern": {
			map[string]string{"mobile-native/src/guide.test.ts": "const shown = \"docs/**a.md**\";\n"},
			"docs/guide.md", nil,
		},
		"TypeScript uses the tree's name as a word": {
			map[string]string{"mobile-native/src/guide.test.ts": "const label = \"docs\", href = \"docs/\";\n"},
			"docs/guide.md", nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			requireRuns(t, reachWith(t, tc.source, tc.changed), tc.want...)
		})
	}
}

func TestMixedChangeRunsTheUnionOfItsFilesLanes(t *testing.T) {
	requireRuns(t, reach(t, "agent/leaf/leaf.go", "mobile-native/src/app.tsx"), slices.Concat([]string{
		"web-unit",
		"web-browser",
		"native",
		"api-package",
	}, fuzzLanes, agentTestLanes, agentRaceLanes, goSourceLanes)...)
}
