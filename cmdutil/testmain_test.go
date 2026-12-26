package cmdutil

import (
	"os"
	"testing"

	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// TestMain runs the package's tests with TMPDIR and the user cache directory
// redirected into a private root that is removed when the run ends, so tests
// never touch the developer's real temp directory.
func TestMain(m *testing.M) {
	os.Exit(sandboxtest.Run(m, "evener-cmdutil-test-"))
}
