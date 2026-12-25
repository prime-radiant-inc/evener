package evener_test

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCoverageFloorPrintsNoPercentageForAnIncompleteRun runs the real
// coverage-floor.sh, and so the real go toolchain, on small modules. Each one
// holds a healthy package beside a package that cannot be measured, so a
// percentage in the row would be a number with part of the suite left out.
func TestCoverageFloorPrintsNoPercentageForAnIncompleteRun(t *testing.T) {
	t.Parallel()
	const importTesting = "package broken\n\nimport \"testing\"\n\n"
	for _, tc := range []struct {
		name string
		// brokenTest is the test file of package broken; "" leaves the package
		// out, so the module is complete.
		brokenTest string
		// timeout is the per-package go test timeout; "" means one no healthy
		// package reaches.
		timeout  string
		measured bool
	}{
		{name: "complete", measured: true},
		{name: "failing test", brokenTest: importTesting + "func TestV(t *testing.T) { t.Fatal(V()) }\n"},
		{name: "panic", brokenTest: importTesting + "func TestV(t *testing.T) { panic(V()) }\n"},
		{name: "timeout", brokenTest: importTesting + "func TestV(t *testing.T) { select {} }\n", timeout: "1s"},
		{name: "does not build", brokenTest: importTesting + "func TestV(t *testing.T) { undefined() }\n"},
		{name: "does not parse", brokenTest: "not go\n"},
		{
			name: "exits zero without running",
			brokenTest: "package broken\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
				"func TestMain(m *testing.M) { os.Exit(0) }\n\nfunc TestV(t *testing.T) { V() }\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			module := t.TempDir()
			files := map[string]string{
				"go.mod":            "module example.test/covered\n\ngo 1.27.0\n",
				"healthy/v.go":      "package healthy\n\nfunc V() int { return 1 }\n",
				"healthy/v_test.go": "package healthy\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) { V() }\n",
				"broken/v.go":       "package broken\n\nfunc V() int { return 1 }\n",
				"broken/v_test.go":  tc.brokenTest,
				"untested/v.go":     "package untested\n\nfunc V() int { return 1 }\n",
			}
			if tc.brokenTest == "" {
				delete(files, "broken/v.go")
				delete(files, "broken/v_test.go")
			}
			for name, body := range files {
				path := filepath.Join(module, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			repo, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(repo, module)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "scripts/coverage/coverage-floor.sh", "--go-only", "--modules", rel, "--timeout", cmp.Or(tc.timeout, "2m"))
			// The modules stand outside this repository's workspace, so a GOWORK
			// inherited from a gate must not name it for them. The scratch a
			// failed run keeps on purpose goes away with the test.
			cmd.Env = append(os.Environ(), "GOWORK=", "TMPDIR="+t.TempDir())
			out, runErr := cmd.CombinedOutput()
			_, row, _ := strings.Cut(string(out), "\n")
			if tc.measured {
				// One of the module's two statements is reached: the untested
				// package stays in the denominator.
				if runErr != nil || !strings.Contains(row, "50.0%") {
					t.Fatalf("a complete run: err %v, want a 50.0%% row:\n%s", runErr, out)
				}
				return
			}
			if runErr == nil {
				t.Errorf("exit 0 for an incomplete run:\n%s", out)
			}
			if strings.Contains(row, "%") {
				t.Errorf("the row carries a percentage:\n%s", out)
			}
		})
	}
}
