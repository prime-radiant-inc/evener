// Package reachtest is the repository that the tests of the lanes' rules, of the
// pull request plan and of the shadow gate change.
package reachtest

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
)

// Files is a small workspace shaped like the real one: a root module
// holding the hub, the dev binary and the evener command, a separate agent
// module, a llm module that nothing in the root module imports, and the
// TypeScript trees beside them.
func Files() map[string]string {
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

// Commit commits the files in a new repository, and returns its root.
func Commit(t *testing.T, files map[string]string) string {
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
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	return root
}
