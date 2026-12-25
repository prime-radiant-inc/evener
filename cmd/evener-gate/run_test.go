package gate

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-cilanes/reach/reachtest"
	"primeradiant.com/evener/gittest"
)

func TestMain(m *testing.M) {
	remove, err := gittest.IsolateProcess()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	remove()
	os.Exit(code)
}

func TestGitRunsIsolated(t *testing.T) {
	gittest.RequireIsolated(t, git)
}

// commitFixture commits the fixture, and returns the repository's root.
func commitFixture(t *testing.T) string {
	t.Helper()
	files := reachtest.Files()
	files[workflowFile] = fixtureWorkflow()
	return reachtest.Commit(t, files)
}

// fixtureWorkflow is a ci.yml with every job and matrix cell of the catalog,
// each matrix job naming its cells the way ci.yml does. Its jobs may take 30
// minutes.
func fixtureWorkflow() string {
	cells := map[string][]string{}
	for _, l := range catalog {
		cells[l.Job] = append(cells[l.Job], l.Cell)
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
