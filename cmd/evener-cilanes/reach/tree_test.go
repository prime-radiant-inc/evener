package reach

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
