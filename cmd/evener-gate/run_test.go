package gate

import (
	"os"
	"testing"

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

// commitFixture writes the fixture into a real repository and commits it,
// returning the repository root.
func commitFixture(t *testing.T) string {
	t.Helper()
	root := writeFixture(t, fixtureFiles())
	gittest.Run(t, root, "init", "-q", "-b", "main")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "base")
	return root
}
