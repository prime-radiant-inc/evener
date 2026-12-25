package cilanes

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
		".github/workflows/ci.yml":                        "name: CI\n",
		".tool-versions":                                  "golang 1.27.0\n",
		"go.sum":                                          "",
		"cmd/evener-hub/frontend/scripts/guard/run.mjs":   "export {};\n",
		"cmd/evener-hub/frontend/src/dev/fixtures/tsv.go": "package fixtures\n",
	}
}

// writeFixture writes the files under a temporary root and returns the root
// and the sorted file list, standing in for git ls-files.
func writeFixture(t *testing.T, files map[string]string) (string, []string) {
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
	return root, slices.Sorted(maps.Keys(files))
}

func planFixture(t *testing.T, changed ...string) plan {
	t.Helper()
	return planFixtureWith(t, nil, changed...)
}

// planFixtureWith plans a change against the fixture plus extra files.
func planFixtureWith(t *testing.T, extra map[string]string, changed ...string) plan {
	t.Helper()
	files := fixtureFiles()
	maps.Copy(files, extra)
	root, tracked := writeFixture(t, files)
	ws, err := loadWorkspace(root, tracked)
	if err != nil {
		t.Fatal(err)
	}
	return planLanes(ws, changed)
}

func allLaneIDs() []string {
	var ids []string
	for _, l := range catalog {
		ids = append(ids, l.id())
	}
	return ids
}

// requireRuns checks the plan runs exactly the lanes named and skips the rest.
func requireRuns(t *testing.T, p plan, want ...string) {
	t.Helper()
	var got []string
	for _, id := range allLaneIDs() {
		if p.runs(id) {
			got = append(got, id)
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
		"docs/developing-evener/testing.md",
		"README.md",
		"cmd/evener-hub/testdata/fixture.txt",
		"testing-budget.json",
	} {
		t.Run(changed, func(t *testing.T) {
			requireRuns(t, planFixture(t, changed), allLaneIDs()...)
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
			requireRuns(t, planFixture(t, changed), allLaneIDs()...)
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
				requireRuns(t, planFixture(t, changed), allLaneIDs()...)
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
			requireRuns(t, planFixture(t, changed), allLaneIDs()...)
		})
	}
}

func TestNoChangedFilesRunsEveryLane(t *testing.T) {
	requireRuns(t, planFixture(t), allLaneIDs()...)
}

// The Go source lanes analyze or compile every package, so any Go change
// runs them.
var goSourceLanes = []string{"static-build", "lint-golangci", "lint-tagged", "fuzz-checks"}

// The lanes that split one package set, or one module, across runners.
var (
	agentTestLanes = []string{"tests-parts/agent-1", "tests-parts/agent-2", "tests-parts/nonroot-rest"}
	agentRaceLanes = []string{
		"race-module-shards/agent-1", "race-module-shards/agent-2", "race-module-shards/agent-3",
		"race-module-shards/agent-subpackages",
	}
	hubPartLanes = []string{
		"tests-parts/root-hub-1", "tests-parts/root-hub-2",
		"race-root-parts/hub-1", "race-root-parts/hub-2", "race-root-parts/hub-3", "race-root-parts/hub-4",
	}
	cliPartLanes      = []string{"tests-parts/root-cli", "race-root-parts/cli"}
	repoPartLanes     = []string{"tests-parts/root-repo", "race-root-parts/repo"}
	internalPartLanes = []string{"tests-parts/root-internal", "race-root-parts/internal"}
	restPartLanes     = []string{"tests-parts/root-rest", "race-root-parts/rest"}
)

func TestLeafAgentPackageRunsOnlyTheAgentModuleLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "agent/leaf/leaf.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, agentTestLanes, agentRaceLanes, goSourceLanes)...)
}

// The hub imports agent/session and cmd/evener imports the hub, so a change
// there reaches every lane that runs either, through the import graph; and
// agent/leaf's tests build cmd/evener through internal/prebuilt, a package of
// the root module's internal part.
func TestImportedAgentPackageRunsTheLanesOfItsImporters(t *testing.T) {
	requireRuns(t, planFixture(t, "agent/session/session.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"hub-integration",
		"web-browser",
	}, agentTestLanes, agentRaceLanes, hubPartLanes, cliPartLanes, internalPartLanes, goSourceLanes)...)
}

// A package's tests are not part of what its importers build, so a change
// to them runs only the lanes that run the package itself.
func TestTestOnlyChangeRunsOnlyItsOwnPackagesLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "agent/session/session_test.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, agentTestLanes, agentRaceLanes, goSourceLanes)...)
}

// The browser gate starts its server from the dev binary, so the packages that
// binary imports reach web-browser. The web unit gate runs on the gate binary
// and is not reached.
func TestDevBinaryDependencyRunsWebBrowser(t *testing.T) {
	requireRuns(t, planFixture(t, "agent/tool/tool.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"web-browser",
	}, agentTestLanes, agentRaceLanes, restPartLanes, goSourceLanes)...)
}

// The web unit gate runs on the gate binary, so the packages it imports reach
// the web-unit lane.
func TestGateBinaryDependencyRunsWebUnit(t *testing.T) {
	requireRuns(t, planFixture(t, "internal/gatekit/gatekit.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"web-unit",
	}, internalPartLanes, restPartLanes, goSourceLanes)...)
}

// The hub's tests build ./cmd/evener, and agent/leaf's tests import
// internal/prebuilt, which names it; so a package the command imports
// reaches both packages' lanes although neither imports it.
func TestPackageBuiltByATestRunsThatTestsLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "cmd/evener/internal/cli/cli.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"hub-integration",
		"web-browser",
	}, agentTestLanes, agentRaceLanes, hubPartLanes, cliPartLanes, internalPartLanes, restPartLanes, goSourceLanes)...)
}

func TestRootModuleLeafRunsOnlyTheRootRestLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "cmd/evener-doctor/doctor.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, restPartLanes, goSourceLanes)...)
}

// A deleted package's files no longer exist, and the change still reaches
// every lane its module's tests belong to.
func TestDeletedPackageStillRunsItsModuleLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "cmd/evener-gone/gone.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, restPartLanes, goSourceLanes)...)
}

// The TypeScript lanes, plus the build that embeds the frontend.
var typeScriptLanes = []string{"web-unit", "web-browser", "native", "api-package", "static-build"}

// The hub's tests read frontend/src by path, so a frontend change runs the
// hub's lanes. Only its tests read it, so the hub's importers (cmd/evener,
// and through it agent/leaf's tests) stay skipped.
func TestFrontendChangeRunsTheGoPackagesThatReadIt(t *testing.T) {
	requireRuns(t, planFixture(t, "cmd/evener-hub/frontend/src/turn.ts"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"hub-integration",
	}, hubPartLanes, typeScriptLanes)...)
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
			requireRuns(t, planFixture(t, changed), typeScriptLanes...)
		})
	}
}

// //go:embed names a path the package compiles in, so what embeds it is
// changed for every importer too: cmd/evener, and agent/leaf's tests.
func TestEmbeddedFileRunsTheEmbeddingPackagesLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "cmd/evener-hub/frontend/dist/PLACEHOLDER"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"hub-integration",
	}, agentTestLanes, agentRaceLanes, hubPartLanes, cliPartLanes, internalPartLanes, typeScriptLanes)...)
}

// An embedded directory takes in its Go files too, tests and all: they are a
// package of their own that nothing imports, and part of the build of the
// package that embeds them. A pattern that does not match them does not.
func TestEmbeddedGoSourceRunsTheEmbeddingPackagesLanes(t *testing.T) {
	bundle := map[string]string{
		"internal/bundled/bundled.go":               "package bundled\n\nimport \"embed\"\n\n//go:embed agents/*.md all:skills\nvar Files embed.FS\n",
		"internal/bundled/agents/helper/run.go":     "package helper\n",
		"internal/bundled/skills/jobs/poll.go":      "package main\n",
		"internal/bundled/skills/jobs/poll_test.go": "package main\n",
		"agent/tool/tool.go":                        "package tool\n\nimport _ \"fixture.test/repo/internal/bundled\"\n\nfunc Use() {}\n",
	}
	embedder := planFixtureWith(t, bundle, "internal/bundled/bundled.go")
	if !embedder.runs("race-module-shards/agent-1") {
		t.Fatalf("the embedding package runs %v", embedder.why)
	}
	for _, file := range []string{"internal/bundled/skills/jobs/poll.go", "internal/bundled/skills/jobs/poll_test.go"} {
		got := planFixtureWith(t, bundle, file)
		for _, id := range allLaneIDs() {
			if embedder.runs(id) && !got.runs(id) {
				t.Errorf("%s skips %s, which runs for the package that embeds it", file, id)
			}
		}
	}
	if got := planFixtureWith(t, bundle, "internal/bundled/agents/helper/run.go"); got.runs("race-module-shards/agent-1") {
		t.Errorf("a Go file no pattern matches runs the lanes of the package beside it: %v", got.why)
	}
}

// Go accepts an embed pattern bare, in double quotes or in back quotes, with
// all: inside the quotes, and a quoted pattern may hold spaces.
func TestQuotedEmbedPatternRunsTheEmbeddingPackagesLanes(t *testing.T) {
	const file = "cmd/evener-hub/frontend/icon set/logo.svg"
	for _, pattern := range []string{
		`"frontend/icon set"`,
		"`frontend/icon set`",
		`"all:frontend/icon set"`,
		"`all:frontend/icon set/*.svg`",
		`embed.go "frontend/icon set/logo.svg"`,
	} {
		t.Run(pattern, func(t *testing.T) {
			got := planFixtureWith(t, map[string]string{
				"cmd/evener-hub/embed.go": "package hub\n\nimport \"embed\"\n\n//go:embed " + pattern + "\nvar icons embed.FS\n",
				file:                      "<svg/>\n",
			}, file)
			for _, id := range hubPartLanes {
				if !got.runs(id) {
					t.Errorf("an embedded file skips %s, which tests the package embedding it: %v", id, got.why)
				}
			}
		})
	}
	unembedded := planFixtureWith(t, map[string]string{file: "<svg/>\n"}, file)
	for _, id := range hubPartLanes {
		if unembedded.runs(id) {
			t.Errorf("%s runs without an embed: %v", id, unembedded.why)
		}
	}
}

// llm's test reads ../mobile-native/app.json, resolved from its own directory.
func TestPackageRelativeReadRunsTheReadersLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "mobile-native/app.json"), append([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"race-module-shards/nonagent",
		"tests-parts/nonroot-rest",
	}, typeScriptLanes...)...)
}

// Go source inside a TypeScript tree is both: a root module package's source
// and a change to the tree.
func TestGoSourceInsideATypeScriptTreeIsAPackageAndATreeChange(t *testing.T) {
	requireRuns(t, planFixture(t, "cmd/evener-hub/frontend/src/dev/fixtures/tsv.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, restPartLanes, goSourceLanes, typeScriptLanes)...)
}

// "." and ".." are everywhere in Go source (string splits, relative walks
// from a package directory) and name no package: the root package's own
// change reaches only the root module.
func TestRootPackageChangeRunsOnlyTheRootModuleLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "evener_test.go"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, repoPartLanes, goSourceLanes)...)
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
			requireRuns(t, planFixtureWith(t, extra, "agent/leaf/leaf.go"), slices.Concat([]string{
				"fuzz-parts/agent",
				"fuzz-parts/others",
				"race-module-shards/nonagent",
			}, agentTestLanes, agentRaceLanes, goSourceLanes)...)
			requireRuns(t, planFixtureWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), append([]string{
				"fuzz-parts/agent",
				"fuzz-parts/others",
				"race-module-shards/nonagent",
				"tests-parts/nonroot-rest",
			}, typeScriptLanes...)...)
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
	requireRuns(t, planFixtureWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
	}, repoPartLanes, typeScriptLanes)...)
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
		"hands its code a climb as input": `package audit

var hostile = []string{"..", "../..", "a/b"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			extra := map[string]string{"llm/audit/audit_test.go": test}
			requireRuns(t, planFixtureWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), typeScriptLanes...)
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
	requireRuns(t, planFixtureWith(t, extra, "cmd/evener-hub/frontend/src/other.ts"), typeScriptLanes...)
}

// TypeScript tests that pin Go constants read the Go source itself: a ?raw
// import resolved from the importing file, or a path resolved from the
// tree, where vitest runs. A change to that Go file runs the TypeScript
// lanes; Go nothing in a tree names still skips them.
func TestGoFileATypeScriptTestReadsRunsTheTypeScriptLanes(t *testing.T) {
	leafLanes := slices.Concat([]string{"fuzz-parts/agent", "fuzz-parts/others"}, agentTestLanes, agentRaceLanes, goSourceLanes)
	for name, reader := range map[string]map[string]string{
		"raw import from the file": {"appwire-client/typescript/src/leaf.test.ts": "import leafGo from \"../../../agent/leaf/leaf.go?raw\";\n"},
		"path from the tree":       {"mobile-native/src/leaf.test.ts": "const s = readFileSync(path.resolve(process.cwd(), '../agent/leaf/leaf.go'), 'utf8');\n"},
	} {
		t.Run(name, func(t *testing.T) {
			requireRuns(t, planFixtureWith(t, reader, "agent/leaf/leaf.go"), append(leafLanes, typeScriptLanes...)...)
			requireRuns(t, planFixtureWith(t, reader, "agent/leaf/leaf_test.go"), leafLanes...)
		})
	}
}

func TestMixedChangeRunsTheUnionOfItsFilesLanes(t *testing.T) {
	requireRuns(t, planFixture(t, "agent/leaf/leaf.go", "mobile-native/src/app.tsx"), slices.Concat([]string{
		"fuzz-parts/agent",
		"fuzz-parts/others",
		"web-unit",
		"web-browser",
		"native",
		"api-package",
	}, agentTestLanes, agentRaceLanes, goSourceLanes)...)
}

func TestOutputsNameSkippedJobsAndExcludedCells(t *testing.T) {
	var out strings.Builder
	if err := planFixture(t, "agent/leaf/leaf.go").writeOutputs(&out); err != nil {
		t.Fatal(err)
	}
	got := parseOutputs(t, out.String())
	want := map[string]string{
		"skip":                       `["web-unit","web-browser","native","api-package","race-root-parts","hub-integration"]`,
		"exclude_tests_parts":        `[{"scope":"root-hub-1"},{"scope":"root-hub-2"},{"scope":"root-cli"},{"scope":"root-repo"},{"scope":"root-index"},{"scope":"root-internal"},{"scope":"root-rest"}]`,
		"exclude_race_root_parts":    `[]`,
		"exclude_race_module_shards": `[{"scope":"nonagent"}]`,
		"exclude_fuzz_parts":         `[]`,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("outputs = %q\nwant %q", got, want)
	}
}

func TestOutputsForAFullRunSkipNothing(t *testing.T) {
	var out strings.Builder
	if err := planFixture(t, "Makefile").writeOutputs(&out); err != nil {
		t.Fatal(err)
	}
	got := parseOutputs(t, out.String())
	want := map[string]string{
		"skip":                       `[]`,
		"exclude_tests_parts":        `[]`,
		"exclude_race_root_parts":    `[]`,
		"exclude_race_module_shards": `[]`,
		"exclude_fuzz_parts":         `[]`,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("outputs = %q\nwant %q", got, want)
	}
}

func parseOutputs(t *testing.T, text string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for line := range strings.Lines(text) {
		name, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if !ok {
			t.Fatalf("output line %q is not name=value", line)
		}
		got[name] = value
	}
	return got
}
